// Command saas-gateway is saas-core's api-gateway rebuilt on weft: the single
// public entry point that proxies /api/v1/{auth,users,chat,notifications}/ to
// their services, limits requests per client address, enforces the minimum
// app version, and serves the app version policy to the reviewer console.
//
// The HTTP contract, the MongoDB collections (platform_versions, admin_audit)
// and the Redis rate-limit buckets are those of the original service, so it
// can replace it in place. Differences are listed in docs/ports/saas-gateway.md.
//
//	/api/v1/auth/*, /users/*, /chat/*, /notifications/*   proxied (prefix /api/v1 removed)
//	GET  /health                                           liveness
//	GET  /health/internal                                  liveness for services (any service certificate)
//	GET  /                                                 service info
//	GET|PUT /api/v1/admin/version-config                   version policy             (X-Admin-Token)
//	GET|PUT|POST /admin/version                            version policy             (reviewer-console certificate + reviewer token)
//	GET  /admin/internal/audit                             admin audit records        (auth-service certificate)
//
// Environment (in addition to the kit's):
//
//	AUTH_SERVICE_URL, USER_SERVICE_URL, CHAT_SERVICE_URL, NOTIFICATION_SERVICE_URL   backends (https outside dev)
//	PUBLIC_TLS_CERT_PATH, PUBLIC_TLS_KEY_PATH   the external certificate (the edge proxy verifies it)
//	TLS_CERT_PATH, TLS_KEY_PATH, TLS_CA_PATH    the internal certificate, served to SNI "api-gateway", and the mTLS client identity
//	ALLOWED_ORIGIN         browser origins allowed (comma-separated, default http://localhost:3000; "*" in dev only)
//	TRUSTED_PROXY_IPS      the edge proxy: IPs or CIDR ranges allowed to report X-Forwarded-For (default 127.0.0.1,::1)
//	ADMIN_API_TOKEN        operator credential of /api/v1/admin/version-config
//	VERSION_CACHE_TTL      age at which the version policy is read again, in the background (default 5s; 0 reads MongoDB on every request)
//	LEGACY_GATEWAY_SECRET  optional: sent as X-Gateway-Secret while a backend is still the original service
//	LEGACY_INTERNAL_TOKEN  optional: sent to auth-service as X-Internal-Token while it is still the original service
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/adminaudit"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/version"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("api-gateway", func(s *service.Service) error { return setup(s, db.Database()) },
		append(serviceOptions(),
			// Redis only shares the rate limits between instances.
			service.With(redis.New(redis.Required(), redis.Provide(redis.CapLimits)), db))...)
}

// internalServerName is the name saas-net callers (the reviewer console,
// auth-service) dial: https://api-gateway:<port>. A client that asks for it
// gets the internal certificate, signed by the internal CA, so it can verify
// the gateway's admin routes; everyone else, Caddy's edge hop included, gets
// the external certificate.
const internalServerName = "api-gateway"

// serviceOptions is how the kit is told what kind of service this is.
func serviceOptions() []service.Option {
	return []service.Option{
		service.PublicListener(), service.WithInternalIdentity(internalServerName),
		service.WithoutBus(), service.WithBodyLimit(bodyLimit),
		// -check-env validates the gateway's own variables too.
		service.WithConfigCheck(func(env *config.Env, cfg service.Config) { loadSettings(env, cfg.Dev) }),
	}
}

// Certificate names of the saas-core services that call the gateway's own
// routes (the first DNS SAN of each certificate in saas-core's infrastructure/certs).
const (
	callerAuthService = "auth-service"
	callerConsole     = "reviewer-console"
)

// settings are the gateway's own variables.
type settings struct {
	routes                       []Route
	origins                      originPolicy
	trusted                      trustedProxies
	adminToken                   string
	legacySecret, legacyInternal string
	ttl                          time.Duration
}

// loadSettings reads and checks the gateway's own variables. It connects to
// nothing, so -check-env runs it too (service.WithConfigCheck) and setup runs
// the same code: what the pre-flight accepts is what start-up accepts.
func loadSettings(env *config.Env, dev bool) settings {
	var st settings
	st.routes = loadRoutes(env, dev)
	st.origins = loadOrigins(env, dev)
	var err error
	st.trusted, err = parseTrustedProxies(env.List("TRUSTED_PROXY_IPS", "127.0.0.1", "::1"))
	env.Check(err)
	st.adminToken = env.Secret("ADMIN_API_TOKEN")
	st.legacySecret = env.OptionalSecret("LEGACY_GATEWAY_SECRET")
	st.legacyInternal = env.OptionalSecret("LEGACY_INTERNAL_TOKEN")
	st.ttl = env.Duration("VERSION_CACHE_TTL", 5*time.Second)
	return st
}

func setup(s *service.Service, db *gomongo.Database) error {
	st := loadSettings(s.Env, s.Config.Dev)
	if err := s.Env.Err(); err != nil {
		return err
	}
	routes, origins, trusted := st.routes, st.origins, st.trusted
	adminToken, legacySecret, legacyInternal, ttl := st.adminToken, st.legacySecret, st.legacyInternal, st.ttl

	versions, audit, err := openStores(s, db, ttl)
	if err != nil {
		return err
	}
	authSvc, err := svcclient.New(svcclient.Options{Name: "auth-service", BaseURL: routes[0].Target.String(), TLS: s.ClientTLS})
	if err != nil {
		return err
	}

	g := &Gateway{
		log: s.Log, trusted: trusted, origins: origins, transport: newTransport(s), legacySecret: legacySecret,
		// A nil s.Limits (driver missing outside dev) makes both limiters
		// deny: fail closed.
		general: ratelimit.NewRateLimiter(s.Limits, 300, time.Minute, "gateway"),
		sse:     ratelimit.NewRateLimiter(s.Limits, 100, time.Minute, "gateway-sse"),
	}
	admin := &Admin{
		versions: versions, audit: audit, auth: authSvc, events: s.Audit, log: s.Log,
		trusted: trusted, adminToken: adminToken, legacyInternal: legacyInternal,
	}

	// Outermost first: CORS answers preflights before anything is counted, and
	// the version gate runs after the rate limit so a refused client still
	// counts. (The body limit is the kit's, see serviceOptions.)
	s.Use(g.CORS(), g.RateLimit(), VersionGate(versions))

	s.HandleFunc("/health", Health)
	// Any service of the internal CA except this gateway itself.
	s.Handle("/health/internal", servicesOnly(s)(http.HandlerFunc(g.HealthInternal)))
	s.HandleFunc("/api/v1/admin/version-config", admin.VersionConfig)
	s.Handle("/admin/version", servicesOnly(s, callerConsole)(http.HandlerFunc(admin.ReviewerVersion)))
	s.Handle("/admin/internal/audit", servicesOnly(s, callerAuthService)(http.HandlerFunc(admin.AuditList)))
	s.HandleFunc("/", Info)
	g.mount(s, routes)

	described := make([]string, len(routes))
	for i, r := range routes {
		described[i] = r.Prefix + " -> " + r.Target.Host
	}
	s.Log.Info("gateway routes", slog.Any("routes", described))
	return nil
}

// servicesOnly is s.ServicesOnly with the original gateway's answer for a
// caller without a certificate: 403, where the kit answers 401.
func servicesOnly(s *service.Service, allow ...string) httpx.Middleware {
	guard := s.ServicesOnly(allow...)
	return func(next http.Handler) http.Handler {
		guarded := guard(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil && tlsx.PeerName(r.TLS) == "" {
				httpx.WriteSafeError(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
				return
			}
			guarded.ServeHTTP(w, r)
		})
	}
}

// openStores opens the version policy and the admin audit records. Without
// MongoDB they stay in memory, which only dev allows (mongo.Required refuses
// to start otherwise): a policy change that vanishes on restart is not
// acceptable in production.
func openStores(s *service.Service, db *gomongo.Database, ttl time.Duration) (*version.Store, *adminaudit.Store, error) {
	if db == nil {
		if !s.Config.Dev {
			return nil, nil, errors.New("api-gateway needs MongoDB: set MONGO_URI")
		}
		s.Log.Warn("dev: MongoDB not configured; the version policy and admin audit records are in memory and lost on restart")
		return version.NewMemory(), adminaudit.NewMemory(), nil
	}
	ctx, cancel := context.WithTimeout(s.Context(), 10*time.Second)
	defer cancel()
	vs, err := version.NewMongo(ctx, db, ttl)
	if err != nil {
		return nil, nil, err
	}
	return vs, adminaudit.NewMongo(db), nil
}

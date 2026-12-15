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
//	VERSION_CACHE_TTL      how long a read of the version policy is reused (default 5s; 0 reads MongoDB on every request)
//	LEGACY_GATEWAY_SECRET  optional: sent as X-Gateway-Secret while a backend is still the original service
//	LEGACY_INTERNAL_TOKEN  optional: sent to auth-service as X-Internal-Token while it is still the original service
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/adminaudit"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/version"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("api-gateway", func(s *service.Service) error { return setup(s, db.Database()) },
		service.PublicListener(), service.WithoutBus(), service.WithLargeBodies("/"),
		// Redis only shares the rate limits between instances.
		service.With(redis.New(redis.Required(), redis.Provide(redis.CapLimits)), db))
}

// Certificate names of the saas-core services that call the gateway's own
// routes (the first DNS SAN of each certificate in saas-core's infrastructure/certs).
const (
	callerAuthService = "auth-service"
	callerConsole     = "reviewer-console"
)

func setup(s *service.Service, db *gomongo.Database) error {
	env := s.Env
	routes := loadRoutes(env, s.Config.Dev)
	origins := loadOrigins(env, s.Config.Dev)
	trusted, err := parseTrustedProxies(env.List("TRUSTED_PROXY_IPS", "127.0.0.1", "::1"))
	env.Check(err)
	adminToken := env.Secret("ADMIN_API_TOKEN")
	legacySecret := env.OptionalSecret("LEGACY_GATEWAY_SECRET")
	legacyInternal := env.OptionalSecret("LEGACY_INTERNAL_TOKEN")
	ttl := env.Duration("VERSION_CACHE_TTL", 5*time.Second)
	if err := env.Err(); err != nil {
		return err
	}
	if err := listenerTLS(s); err != nil {
		return err
	}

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

	// Outermost first: CORS answers preflights before anything is counted,
	// the body limit applies to everything behind it, and the version gate
	// runs after the rate limit so a refused client still counts.
	s.Use(g.CORS(), BodyLimit(), g.RateLimit(), VersionGate(versions))

	s.HandleFunc("/health", Health)
	// Any service of the internal CA except this gateway itself.
	s.Handle("/health/internal", s.ServicesOnly()(http.HandlerFunc(HealthInternal)))
	s.HandleFunc("/api/v1/admin/version-config", admin.VersionConfig)
	s.Handle("/admin/version", s.ServicesOnly(callerConsole)(http.HandlerFunc(admin.ReviewerVersion)))
	s.Handle("/admin/internal/audit", s.ServicesOnly(callerAuthService)(http.HandlerFunc(admin.AuditList)))
	s.HandleFunc("/", Info)
	g.mount(s, routes)

	described := make([]string, len(routes))
	for i, r := range routes {
		described[i] = r.Prefix + " -> " + r.Target.Host
	}
	s.Log.Info("gateway routes", slog.Any("routes", described))
	return nil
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

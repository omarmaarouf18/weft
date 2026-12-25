// Command saas-notification is saas-core's notification-service rebuilt on
// weft: live notifications over Server-Sent Events, history with read and
// dismiss state, mobile push through FCM, and the reviewer console's admin
// announcements with their audit trail.
//
// The HTTP contract, the MongoDB collections, the Redis channels and the
// calls to auth-service are those of the original service, so it can replace
// it in place. Differences are listed in docs/ports/saas-notification.md.
//
//	GET    /notifications/stream?token=            SSE stream               (user JWT in the query)
//	GET    /notifications/history?limit=&before=   persisted history        (user JWT)
//	POST   /notifications/{id}/read                mark one read            (user JWT)
//	POST   /notifications/read-all                 mark all read            (user JWT)
//	DELETE /notifications/{id}                     dismiss one              (user JWT)
//	DELETE /notifications                          dismiss all              (user JWT)
//	POST   /notifications/send                     dispatch                 (auth, user, chat service certificate)
//	POST   /notifications/broadcast/job-alert      job alert to a tenant    (user-service certificate)
//	GET    /notifications/internal/by-job?job_id=  notifications of a job   (user-service certificate)
//	GET    /notifications/internal/admin-audit     admin audit records      (auth-service certificate)
//	POST   /notifications/internal/account/erase   delete accounts' notifications (auth-service certificate)
//	POST   /admin/notifications/send               admin announcement       (reviewer-console certificate + reviewer token)
//	GET    /admin/notifications/sends[/{id}]       send jobs                (reviewer-console certificate + reviewer token)
//
// /notifications/admin/send and /notifications/admin/sends[/{id}] are served
// as aliases of the admin routes.
//
// Environment (in addition to the kit's):
//
//	JWT_PUBLIC_KEYS or JWT_JWKS_URL   Ed25519 public keys for access-token verification
//	AUTH_SERVICE_URL                  auth-service base URL
//	LEGACY_INTERNAL_TOKEN             optional: sent to auth-service as X-Internal-Token while it is still the original service
//	ALLOWED_ORIGIN                    browser origins allowed on the stream (comma-separated, default http://localhost:3000)
//	FCM_SERVICE_ACCOUNT_JSON, FCM_CREDENTIALS_JSON or FCM_SERVICE_ACCOUNT_JSON_B64   push key (push is off without one)
//	FCM_PROJECT_ID, FCM_ENDPOINT_URL (internal relay), FCM_API_BASE_URL
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/fcm"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("notification-service", func(s *service.Service) error { return setup(s, db.Database()) },
		append(serviceOptions(),
			service.With(redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapLimits, redis.CapPubSub)), db))...)
}

// serviceOptions is how the kit is told what kind of service this is.
func serviceOptions() []service.Option {
	return []service.Option{
		// Notifications fan out over pub/sub; no bus topic is used.
		service.WithoutBus(),
		// -check-env validates the service's own variables too.
		service.WithConfigCheck(checkConfig),
	}
}

// settings are the service's own variables. The base URL of auth-service and
// the token keys are read by the kit (service.Client, TokenVerifier).
type settings struct {
	origins []string
	fcm     fcmSettings
	legacy  string
}

// loadSettings reads and checks the service's own variables. It connects to
// nothing, so -check-env and start-up run the same code. A missing or
// unusable FCM key is not a problem: it turns push off (see loadFCM).
func loadSettings(env *config.Env) settings {
	return settings{
		origins: env.List("ALLOWED_ORIGIN", "http://localhost:3000"),
		fcm:     loadFCM(env),
		legacy:  env.OptionalSecret("LEGACY_INTERNAL_TOKEN"),
	}
}

// checkConfig is what -check-env runs besides the kit's own checks: every
// variable setup needs, the ones the kit reads for it included.
func checkConfig(env *config.Env, _ service.Config) {
	loadSettings(env)
	jwt.VerifierKeysFromEnv(env, jwt.EnvOptions{})
	if base := env.Required("AUTH_SERVICE_URL"); base != "" {
		_, err := svcclient.New(svcclient.Options{Name: "auth-service", BaseURL: base})
		env.Check(err)
	}
}

func setup(s *service.Service, db *gomongo.Database) error {
	if db == nil {
		return errors.New("notification-service needs MongoDB: set MONGO_URI (and MONGO_DATABASE)")
	}
	st, err := store.NewMongoDB(s.Context(), db)
	if err != nil {
		return err
	}
	return wire(s, st)
}

// Certificate names of the saas-core services that call this one (the first
// DNS SAN of each certificate in saas-core's infrastructure/certs).
const (
	callerAuthService = "auth-service"
	callerUserService = "user-service"
	callerChatService = "chat-service"
	callerConsole     = "reviewer-console" // /admin/notifications/*: the reviewer console's backend
)

func wire(s *service.Service, st store.Store) error {
	cfg := loadSettings(s.Env)
	if err := s.Env.Err(); err != nil {
		return err
	}
	fs := cfg.fcm
	jwtm, err := s.TokenVerifier()
	if err != nil {
		return err
	}
	authSvc, err := s.Client("auth-service", legacyToken(cfg.legacy))
	if err != nil {
		return err
	}

	// FCM talks to Google (or an internal relay) with the default TLS roots,
	// not the mesh certificate.
	disp := fcm.NewClient(fs.saJSON, fs.projectID, fs.endpoint, "", "", nil, fcm.WithAPIBaseURL(fs.apiBase))
	s.Log.Info(fs.status)
	if fs.saJSON != "" && fs.endpoint == "" {
		// Mints one access token (sends nothing) so the push status is truthful.
		ctx, cancel := context.WithTimeout(s.Context(), 10*time.Second)
		if status := disp.StartupCheck(ctx); status != "" {
			s.Log.Info(status)
		}
		cancel()
	}
	pusher := NewPusher(disp, authSvc, s.Log)

	hub, err := NewHub(s.Context(), s.PubSub, pusher.Dispatch, s.Log)
	if err != nil {
		return err
	}
	// Streams never end by themselves: end them while the listener drains, or
	// the shutdown waits for them until its timeout. A client reconnects to
	// another instance and gets what it missed there.
	s.OnDrain(hub.Close)
	s.OnShutdown(func(context.Context) error { hub.Close(); return nil })

	identity := &Identity{jwt: jwtm, auth: authSvc, active: newUserCache(5*time.Second, 10000)}
	// A nil s.Limits (driver missing outside dev) makes every limiter deny:
	// fail closed.
	limits := Limits{
		Send:      ratelimit.NewRateLimiter(s.Limits, 300, time.Minute, "notification"),
		Stream:    ratelimit.NewRateLimiter(s.Limits, 30, time.Minute, "notification:stream"),
		AdminSend: ratelimit.NewRateLimiter(s.Limits, 5, time.Hour, "notification:admin:send"),
	}
	n := &Notify{store: st, hub: hub, identity: identity, limits: limits, origins: cfg.origins, log: s.Log, caps: map[string]int{}}
	admin := &Admin{Notify: n, auth: authSvc, audit: s.Audit, ctx: s.Context()}

	// Internal and admin routes accept only the saas-core callers named by
	// their verified certificates (first DNS SAN), each route the narrowest
	// list. api-gateway is on none of them.
	only := func(callers ...string) func(http.HandlerFunc) http.Handler {
		mw := s.ServicesOnly(callers...)
		return func(f http.HandlerFunc) http.Handler { return mw(f) }
	}
	dispatchers := only(callerAuthService, callerUserService, callerChatService)
	fromUsers := only(callerUserService)
	fromAuth := only(callerAuthService)
	console := only(callerConsole)

	s.HandleFunc("GET /notifications/stream", n.Stream)
	s.HandleFunc("GET /notifications/history", n.History)
	s.HandleFunc("POST /notifications/read-all", n.ReadAll)
	s.HandleFunc("POST /notifications/{id}/read", n.MarkRead)
	s.HandleFunc("DELETE /notifications", n.DeleteAll)
	s.HandleFunc("DELETE /notifications/{$}", n.DeleteAll)
	s.HandleFunc("DELETE /notifications/{id}", n.Delete)
	s.Handle("POST /notifications/send", dispatchers(n.Send))
	s.Handle("POST /notifications/broadcast/job-alert", fromUsers(n.BroadcastJobAlert))
	s.Handle("GET /notifications/internal/by-job", fromUsers(n.ByJob))
	s.Handle("GET /notifications/internal/admin-audit", fromAuth(n.AuditList))
	s.Handle("POST /notifications/internal/account/erase", fromAuth(n.EraseAccount))
	for _, prefix := range []string{"/admin/notifications", "/notifications/admin"} {
		s.Handle("POST "+prefix+"/send", console(admin.Send))
		s.Handle("GET "+prefix+"/sends", console(admin.List))
		s.Handle("GET "+prefix+"/sends/{id}", console(admin.Get))
	}
	return nil
}

func decodeJSON(r io.Reader, v any) error {
	return json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(v)
}

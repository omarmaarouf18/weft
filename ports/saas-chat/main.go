// Command saas-chat is saas-core's chat-service rebuilt on weft: real-time
// chat over WebSocket, support tickets with attachments, reviewer actions
// with an audit trail, and live courier locations.
//
// The HTTP contract, the MongoDB collections and the calls to auth-service,
// user-service and notification-service are those of the original service,
// so it can replace it in place. Differences are listed in
// docs/ports/saas-chat.md.
//
//	GET  /chat/ws                          WebSocket (token: header, kyc-console-auth subprotocol, or ?token=)
//	GET  /chat/history?channel=&limit=     channel history, oldest first
//	POST /chat/tickets                     open a ticket                         (user JWT)
//	GET  /chat/tickets/mine                my tickets                            (user JWT)
//	POST /chat/tickets/{id}/attachment     upload JPEG/PNG/PDF ≤ 10 MiB         (ticket member)
//	GET  /chat/attachments/view?token=     signed attachment link
//	GET  /chat/admin/tickets               list    (reviewer-console certificate + reviewer token)
//	POST /chat/admin/tickets/accept        accept  (reviewer-console certificate + reviewer token)
//	POST /chat/admin/tickets/resolve       resolve (reviewer-console certificate + reviewer token)
//	POST /chat/internal/broadcast-location courier position fan-out             (user-service certificate)
//	GET  /chat/internal/overview-stats     ticket counts                         (user-service certificate)
//	GET  /chat/internal/admin-audit        admin audit records                   (auth-service certificate)
//	POST /chat/internal/account/erase      delete accounts' chat data            (auth-service certificate)
//
// Short aliases without /chat (/tickets/mine, /admin/tickets, ...) are
// served for existing clients.
//
// Environment (in addition to the kit's):
//
//	JWT_PUBLIC_KEYS or JWT_JWKS_URL   Ed25519 public keys for access-token verification
//	AUTH_SERVICE_URL, USER_SERVICE_URL, NOTIFICATION_SERVICE_URL
//	ALLOWED_ORIGIN             browser origins allowed to open the WebSocket (comma-separated)
//	STORAGE_BASE_DIR           attachment directory (default ./data/attachments)
//	STORAGE_BASE_URL           public prefix of attachment links (default /api/v1)
//	ATTACHMENT_ENCRYPTION_KEY  64 hex characters (or DOCUMENT_ENCRYPTION_KEY)
//	ATTACHMENT_SIGNING_SECRET  signs attachment links (or DOCUMENT_SIGNING_SECRET)
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/storage"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/ws"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("chat-service", func(s *service.Service) error { return setup(s, db.Database()) },
		append(serviceOptions(),
			service.With(redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapLimits, redis.CapPubSub)), db))...)
}

// serviceOptions is how the kit is told what kind of service this is.
func serviceOptions() []service.Option {
	return []service.Option{
		// Events reach the clients over pub/sub; no bus topic is used.
		service.WithoutBus(),
		service.WithLargeBodies("/chat/tickets/", "/tickets/"),
		// -check-env validates the service's own variables too.
		service.WithConfigCheck(checkConfig),
	}
}

// devEncryptionKey is the DOCUMENT_ENCRYPTION_KEY published in saas-core's
// infrastructure/.env.example. It is a valid AES-256 key, so a deployment that
// copies the example file passes every other check, but attachments encrypted
// with it are readable by anyone who reads that repository. Outside dev the
// service refuses to start with it. The value is never written to a log or an
// error message.
const devEncryptionKey = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

// settings are the service's own variables. The base URLs of the peers and
// the token keys are read by the kit (service.Client, TokenVerifier).
type settings struct {
	encryptionKey string
	storageDir    string
	storageURL    string
	signingSecret string
	origins       []string
}

// loadSettings reads and checks the service's own variables. It connects to
// nothing, so -check-env and start-up run the same code.
func loadSettings(env *config.Env, dev bool) settings {
	st := settings{
		encryptionKey: env.OptionalBlob("ATTACHMENT_ENCRYPTION_KEY"),
		storageDir:    env.String("STORAGE_BASE_DIR", "./data/attachments"),
		storageURL:    env.String("STORAGE_BASE_URL", "/api/v1"),
		signingSecret: env.OptionalSecret("ATTACHMENT_SIGNING_SECRET"),
		origins:       env.List("ALLOWED_ORIGIN"),
	}
	if st.encryptionKey == "" {
		st.encryptionKey = env.OptionalBlob("DOCUMENT_ENCRYPTION_KEY")
	}
	if !dev {
		env.Check(checkEncryptionKey(st.encryptionKey))
	}
	if st.signingSecret == "" {
		st.signingSecret = env.OptionalSecret("DOCUMENT_SIGNING_SECRET")
	}
	if st.signingSecret == "" {
		env.Check(errors.New("config: ATTACHMENT_SIGNING_SECRET is required (attachment links are signed with it)"))
	}
	return st
}

// checkEncryptionKey is the rule for the attachment key outside dev: 64 hex
// characters, or a key ring of them ("id:hex,...", see kit/storage), and none
// of them the published one. The storage checks the ring's ids when it opens.
func checkEncryptionKey(spec string) error {
	if strings.TrimSpace(spec) == "" {
		return errors.New("config: ATTACHMENT_ENCRYPTION_KEY (or DOCUMENT_ENCRYPTION_KEY) is required outside dev")
	}
	for _, item := range strings.Split(spec, ",") {
		key := strings.TrimSpace(item)
		if _, k, ok := strings.Cut(key, ":"); ok {
			key = k
		}
		if raw, err := hex.DecodeString(key); err != nil || len(raw) != 32 {
			return errors.New("config: ATTACHMENT_ENCRYPTION_KEY (or DOCUMENT_ENCRYPTION_KEY) must be 64 hex characters (32 bytes)")
		}
		if strings.EqualFold(key, devEncryptionKey) {
			return errors.New("config: refusing to start: the attachment encryption key is the published development key; generate a unique key (openssl rand -hex 32) before deploying outside local/test")
		}
	}
	return nil
}

// checkConfig is what -check-env runs besides the kit's own checks: every
// variable setup needs, the ones the kit reads for it included.
func checkConfig(env *config.Env, cfg service.Config) {
	loadSettings(env, cfg.Dev)
	jwt.VerifierKeysFromEnv(env, jwt.EnvOptions{})
	for _, peer := range []string{"auth-service", "user-service", "notification-service"} {
		if base := env.Required(service.EnvName(peer) + "_URL"); base != "" {
			_, err := svcclient.New(svcclient.Options{Name: peer, BaseURL: base})
			env.Check(err)
		}
	}
}

// deps lets tests swap the store and storage.
type deps struct {
	store Store
	files storage.Storage
}

func setup(s *service.Service, db *gomongo.Database) error {
	if db == nil {
		return errors.New("chat-service needs MongoDB: set MONGO_URI (and MONGO_DATABASE)")
	}
	cfg := loadSettings(s.Env, s.Config.Dev)
	if err := s.Env.Err(); err != nil {
		return err
	}
	st, err := NewMongoStore(s.Context(), db)
	if err != nil {
		return err
	}
	files, err := openStorage(s, cfg)
	if err != nil {
		return err
	}
	return wire(s, cfg, deps{store: st, files: files})
}

// openStorage opens encrypted attachment storage. Outside dev a broken
// configuration stops startup; in dev the routes answer 503 instead.
func openStorage(s *service.Service, cfg settings) (storage.Storage, error) {
	files, err := storage.NewLocalStorage(cfg.storageDir, cfg.encryptionKey, s.Config.AppEnv)
	if err != nil {
		if !s.Config.Dev {
			return nil, err
		}
		s.Log.Warn("attachment storage unavailable; attachment routes answer 503", slog.String("error", err.Error()))
		return nil, nil
	}
	s.OnShutdown(func(context.Context) error { return files.Close() })
	return files, nil
}

func wire(s *service.Service, cfg settings, d deps) error {
	jwtm, err := s.TokenVerifier()
	if err != nil {
		return err
	}
	authSvc, err := s.Client("auth-service")
	if err != nil {
		return err
	}
	userSvc, err := s.Client("user-service")
	if err != nil {
		return err
	}
	notifySvc, err := s.Client("notification-service")
	if err != nil {
		return err
	}

	if ms, ok := d.store.(*MongoStore); ok {
		if n, err := ms.ReleaseStrandedAgents(s.Context()); err != nil {
			s.Log.Warn("releasing stranded agents failed", slog.String("error", err.Error()))
		} else if n > 0 {
			s.Log.Info("released stranded agents", slog.Int64("count", n))
		}
	}

	identity := &Identity{jwt: jwtm, store: d.store, auth: authSvc, active: newActiveCache(5*time.Second, 10000)}
	hub := ws.NewHub(ws.Options{PubSub: s.PubSub, AllowedOrigins: cfg.origins, Subprotocols: []string{consoleSubprotocol},
		ChannelPrefix: "chat:ws:", Logger: s.Log})
	s.OnShutdown(func(context.Context) error { hub.Close(); return nil })

	// A nil s.Limits (driver missing outside dev) makes every limiter deny:
	// fail closed.
	limits := Limits{
		Connect:   ratelimit.NewRateLimiter(s.Limits, 30, time.Minute, "chat:ws"),
		Subscribe: ratelimit.NewRateLimiter(s.Limits, 30, time.Minute, "chat:wssub"),
		Message:   ratelimit.NewRateLimiter(s.Limits, 60, time.Minute, "chat:wsmsg"),
		Tickets:   ratelimit.NewRateLimiter(s.Limits, 5, time.Minute, "chat"),
	}
	chat := &Chat{store: d.store, identity: identity, access: &Access{store: d.store, identity: identity, users: userSvc},
		hub: hub, audit: s.Audit, log: s.Log, limits: limits, historyMx: 500}
	tickets := &Tickets{chat: chat, notify: notifySvc, events: s.PubSub}
	att := &Attachments{chat: chat, files: d.files, signer: newURLSigner(cfg.signingSecret),
		baseURL: cfg.storageURL, ttl: 24 * time.Hour}

	// Admin and internal routes accept only the saas-core callers named by
	// their verified certificates (first DNS SAN), each route the narrowest
	// list. api-gateway is on none of them: what it forwards from the
	// internet never reaches an admin or internal route.
	only := func(callers ...string) func(http.HandlerFunc) http.Handler {
		mw := s.ServicesOnly(callers...)
		return func(f http.HandlerFunc) http.Handler { return mw(f) }
	}
	console := only(callerConsole)
	fromUsers := only(callerUserService)
	fromAuth := only(callerAuthService)

	routes := []struct {
		pattern string
		h       http.Handler
		alias   bool // also served without the /chat prefix
	}{
		{"GET /chat/ws", http.HandlerFunc(chat.Socket), false},
		{"GET /chat/history", http.HandlerFunc(chat.History), false},
		{"POST /chat/tickets", http.HandlerFunc(tickets.Create), false},
		{"GET /chat/tickets/mine", http.HandlerFunc(tickets.Mine), true},
		{"POST /chat/tickets/{id}/attachment", http.HandlerFunc(att.Upload), true},
		{"POST /chat/tickets/attachment", http.HandlerFunc(att.Upload), true},
		{"GET /chat/attachments/view", http.HandlerFunc(att.View), true},
		{"GET /chat/admin/tickets", console(tickets.AdminList), true},
		{"POST /chat/admin/tickets/accept", console(tickets.Accept), true},
		{"POST /chat/admin/tickets/resolve", console(tickets.Resolve), true},
		{"POST /chat/admin/tickets/transfer", console(tickets.Transfer), true},
		{"POST /chat/internal/broadcast-location", fromUsers(chat.BroadcastLocation), false},
		{"GET /chat/internal/overview-stats", fromUsers(tickets.Overview), false},
		{"GET /chat/internal/admin-audit", fromAuth(tickets.AuditList), false},
		{"POST /chat/internal/account/erase", fromAuth(att.EraseAccount), false},
	}
	for _, rt := range routes {
		s.Handle(rt.pattern, rt.h)
		if rt.alias {
			method, path, _ := cutPattern(rt.pattern)
			s.Handle(method+" "+path[len("/chat"):], rt.h)
		}
	}
	return nil
}

// Certificate names of the saas-core services that call this one (the first
// DNS SAN of each certificate in saas-core's infrastructure/certs).
const (
	callerConsole     = "reviewer-console" // /chat/admin/*: the reviewer console's backend
	callerUserService = "user-service"     // courier location fan-out, overview stats
	callerAuthService = "auth-service"     // admin audit aggregation, account erase
)

func cutPattern(p string) (method, path string, ok bool) {
	for i := 0; i < len(p); i++ {
		if p[i] == ' ' {
			return p[:i], p[i+1:], true
		}
	}
	return "", p, false
}

func writeJSON(w http.ResponseWriter, status int, v any) { httpx.WriteJSON(w, status, v) }

func writeErr(w http.ResponseWriter, status int, msg string) {
	httpx.WriteJSON(w, status, map[string]string{"error": msg})
}

func decodeJSON(r io.Reader, v any) error {
	return json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(v)
}

// Command saas-auth is saas-core's auth-service rebuilt on weft: sign-up and
// sign-in with e-mail one-time codes, token issue and refresh, password
// reset, e-mail change, KYB/KYE document upload and review, account
// suspension, device tokens and the merged admin audit view.
//
// The HTTP contract, the MongoDB collections (users, audit_log, reviewers,
// pending_signups, pending_email_changes, admin_audit), the token claims, the
// Redis revocation keys and the encrypted document format are those of the
// original service, so it can replace it in place. Differences are listed in
// docs/ports/saas-auth.md.
//
//	POST /auth/signup, /auth/login, /auth/verify-otp, /auth/resend-otp, /auth/refresh, /auth/logout, ...
//	GET  /auth/user, PATCH|PUT /auth/user, GET /auth/user/public-profile
//	POST /auth/forgot-password, /auth/reset-password/verify-code, /auth/reset-password
//	POST /auth/email-change/request, /auth/email-change/confirm
//	POST /auth/kyb/upload, /auth/kye/upload; GET /auth/documents/view
//	GET|POST /auth/kyb-kye/*, /auth/reviewer/*, /auth/accounts*      (reviewer-console certificate + reviewer token)
//	GET  /auth/reviewer/verify                                       (chat-, user-, notification-service or reviewer-console certificate + reviewer token)
//	GET  /internal/reviewer/verify                                   (api-gateway certificate + reviewer token)
//	*    /auth/internal/*                                            (certificate of an INTERNAL_CALLERS service)
//	GET  /admin/audit, /auth/admin/audit                             (reviewer-console certificate + reviewer token)
//	GET  /internal/jwks                                              (any service certificate): the public token keys
//	GET  /health, /
//
// Environment (in addition to the kit's):
//
//	JWT_SIGNING_KEYS           "kid:base64(32-byte seed),...": the issuer's Ed25519 keys (the first signs)
//	ACCESS_TTL                 lifetime of an access token (default 24h, the original's)
//	OTP_AES_KEY                key of the one-time codes stored in MongoDB (hex; random in dev)
//	DOCUMENT_SIGNING_SECRET    signs the document view URLs
//	DOCUMENT_ENCRYPTION_KEY    AES-256 key of the stored documents (hex, required outside dev)
//	STORAGE_BASE_DIR, STORAGE_BASE_URL   where documents are stored (default ./data/documents) and the URL prefix of their links (default /api/v1)
//	RESEND_API_KEY, RESEND_FROM_EMAIL    e-mail delivery of the codes (required)
//	USER_SERVICE_URL, NOTIFICATION_SERVICE_URL, CHAT_SERVICE_URL, GATEWAY_INTERNAL_URL   peers
//	INTERNAL_CALLERS           certificate names allowed on /auth/internal (default user-service,notification-service,chat-service,reviewer-console)
//	REVIEWER_CALLERS           certificate names allowed to relay reviewer requests (default reviewer-console)
//	LEGACY_INTERNAL_TOKEN      optional: sent as X-Internal-Token to peers that are still the original services
package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/handlers"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otp"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otpcrypto"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
)

// devDocumentEncryptionKey is the DOCUMENT_ENCRYPTION_KEY published in
// saas-core's infrastructure/.env.example. It is a valid AES-256 key, so a
// deployment that copies the example file passes every other check, but
// everything encrypted with it is readable by anyone who reads the
// repository. Outside dev the service refuses to start with it. The value
// is never written to a log or an error message.
const devDocumentEncryptionKey = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

func main() {
	db := mongo.New(mongo.Required())
	service.Main("auth-service", func(s *service.Service) error { return setup(s, db.Database()) },
		service.WithoutBus(),
		// The KYB and KYE uploads carry up to 10 MiB; everything else 1 MiB.
		service.WithLargeBodies("/auth/kyb/upload", "/auth/kye/upload"),
		service.With(redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapLimits, redis.CapPubSub)), db))
}

func setup(s *service.Service, db *gomongo.Database) error {
	env := s.Env
	docSecret := env.Secret("DOCUMENT_SIGNING_SECRET")
	docKey := env.OptionalSecret("DOCUMENT_ENCRYPTION_KEY")
	otpKey := env.OptionalSecret("OTP_AES_KEY")
	baseDir := env.String("STORAGE_BASE_DIR", "./data/documents")
	baseURL := env.String("STORAGE_BASE_URL", "/api/v1")
	resendKey := env.Secret("RESEND_API_KEY")
	resendFrom := env.String("RESEND_FROM_EMAIL", "")
	userURL := env.String("USER_SERVICE_URL", "https://user-service:3003")
	notificationURL := env.String("NOTIFICATION_SERVICE_URL", "https://notification-service:3004")
	chatURL := env.String("CHAT_SERVICE_URL", "https://chat-service:3001")
	gatewayURL := env.String("GATEWAY_INTERNAL_URL", "https://api-gateway:8080")
	internal := env.List("INTERNAL_CALLERS", handlers.CallerUser, handlers.CallerNotification, handlers.CallerChat, handlers.CallerConsole)
	reviewers := env.List("REVIEWER_CALLERS", handlers.CallerConsole)
	legacy := env.OptionalSecret("LEGACY_INTERNAL_TOKEN")
	accessTTL := env.Duration("ACCESS_TTL", 24*time.Hour)
	cloudWatch := env.String("CLOUDWATCH_LOG_GROUP", "")
	if resendFrom == "" {
		env.Check(errors.New("config: RESEND_FROM_EMAIL is required"))
	}
	if docKey == "" && !s.Config.Dev {
		env.Check(errors.New("config: DOCUMENT_ENCRYPTION_KEY is required outside dev"))
	}
	if docKey == devDocumentEncryptionKey && !s.Config.Dev {
		env.Check(errors.New("config: refusing to start: DOCUMENT_ENCRYPTION_KEY is the published development key; generate a unique key (openssl rand -hex 32) before deploying outside local/test"))
	}
	// APP_ENV=local answers OTP codes in the response (dev_otp). A production
	// instance has a CloudWatch log group; the two are never valid together.
	local := strings.EqualFold(s.Config.AppEnv, "local")
	if local && cloudWatch != "" {
		env.Check(errors.New("config: refusing to start with APP_ENV=local while CLOUDWATCH_LOG_GROUP is set (production telemetry and dev_otp exposure are mutually exclusive)"))
	}
	keys, signing := jwt.SigningKeysFromEnv(env, jwt.EnvOptions{Logger: s.Log})
	if err := env.Err(); err != nil {
		return err
	}
	if db == nil {
		return errors.New("auth-service needs MongoDB: set MONGO_URI")
	}

	tokens, err := jwt.New(jwt.Options{Keys: keys, Store: s.KV, Events: s.PubSub, AccessTTL: accessTTL, Dev: s.Config.Dev, Logger: s.Log})
	if err != nil {
		return err
	}
	cipher, err := otpcrypto.NewCipher(otpKey, s.Config.AppEnv)
	if err != nil {
		return err
	}
	if otpKey == "" {
		s.Log.Warn("OTP_AES_KEY not set: using an ephemeral key (codes do not survive a restart)")
	}
	ctx, cancel := context.WithTimeout(s.Context(), 15*time.Second)
	defer cancel()
	users, err := store.NewMongoDB(ctx, db, cipher)
	if err != nil {
		return err
	}
	users.StartOTPCleanup(s.Context(), time.Minute)
	docs, err := storage.NewLocalStorage(baseDir, baseURL, docSecret, docKey, s.Config.AppEnv)
	if err != nil {
		return err
	}

	peers := map[string]*svcclient.Client{}
	for name, url := range map[string]string{"user-service": userURL, "notification-service": notificationURL, "chat-service": chatURL, "api-gateway": gatewayURL} {
		c, err := svcclient.New(svcclient.Options{Name: name, BaseURL: url, TLS: s.ClientTLS})
		if err != nil {
			return err
		}
		peers[name] = c
	}

	a := handlers.NewAuth(handlers.Config{
		Store: users, Dispatcher: otp.NewResendDispatcher(resendKey, resendFrom, s.Log), Storage: docs,
		Tokens: tokens, Limits: s.Limits, Log: s.Log, Audit: s.Audit, Local: local,
		GatewayIdentity: s.Config.GatewayIdentity, InternalCallers: internal, ReviewerCallers: reviewers,
		User: peers["user-service"], Notification: peers["notification-service"], Chat: peers["chat-service"], Gateway: peers["api-gateway"],
		LegacyInternalToken: legacy,
	})
	a.RegisterRoutes(s)

	// Minimal status only: no environment details for unauthenticated callers.
	s.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"service": "auth-service", "version": "0.3.0", "storage": "mongodb"})
	})
	// The public token keys, for the services that verify tokens (JWT_JWKS_URL).
	if signing != nil {
		s.Handle("GET /internal/jwks", s.ServicesOnly()(signing.JWKSHandler()))
	}
	return nil
}

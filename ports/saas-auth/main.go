// Command saas-auth is saas-core's auth-service rebuilt on weft: sign-up and
// sign-in with e-mail one-time codes, token issue and refresh, password
// reset, e-mail change, KYB/KYE document upload and review, account
// suspension, device tokens and the merged admin audit view.
//
// The HTTP contract, the MongoDB collections (users, audit_log, reviewers,
// pending_signups, pending_email_changes, admin_audit,
// restore_keys), the token claims, the
// Redis revocation keys and the encrypted document format are those of the
// original service, so it can replace it in place. Differences are listed in
// docs/ports/saas-auth.md.
//
//	POST /auth/signup, /auth/login, /auth/verify-otp, /auth/resend-otp, /auth/refresh, /auth/logout, ...
//	GET  /auth/user, PATCH|PUT /auth/user, GET /auth/user/public-profile
//	DELETE /auth/user                                                closes the account; it is erased 30 days later
//	POST /auth/restore-key/register[/options], /auth/restore-key/login[/options]   (503 unless RESTORE_KEY_RP_ID is set)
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
//	RESTORE_KEY_RP_ID          domain of the Android restore keys (optional; empty turns them off). Never change it: existing keys stop working
//	RESTORE_KEY_ORIGINS        app signing certificates, android:apk-key-hash:<unpadded base64url SHA-256>,... (required with RESTORE_KEY_RP_ID)
//	LEGACY_INTERNAL_TOKEN      optional: sent as X-Internal-Token to peers that are still the original services
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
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
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey"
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
		append(serviceOptions(),
			service.With(redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapLimits, redis.CapPubSub)), db))...)
}

// serviceOptions is how the kit is told what kind of service this is.
func serviceOptions() []service.Option {
	return []service.Option{
		service.WithoutBus(),
		// The KYB and KYE uploads carry up to 10 MiB; everything else 1 MiB.
		service.WithLargeBodies("/auth/kyb/upload", "/auth/kye/upload"),
		// -check-env validates the service's own variables too.
		service.WithConfigCheck(func(env *config.Env, cfg service.Config) {
			loadSettings(env, cfg, slog.New(slog.DiscardHandler))
		}),
	}
}

// settings are the service's own variables.
type settings struct {
	docSecret, docKey, otpKey      string
	baseDir, baseURL               string
	resendKey, resendFrom          string
	peerURLs                       map[string]string // service name to base URL
	internalCallers, reviewCallers []string
	legacy                         string
	accessTTL                      time.Duration
	restoreKeys                    restorekey.Verifier
	local                          bool // APP_ENV=local
	keys                           jwt.Keys
	signing                        *jwt.SigningKeys
	cipher                         *otpcrypto.Cipher
}

// loadSettings reads and checks the service's own variables. It connects to
// nothing, so -check-env and start-up run the same code. log gets the
// warnings (a random dev signing key).
func loadSettings(env *config.Env, cfg service.Config, log *slog.Logger) settings {
	st := settings{
		docSecret:  env.Secret("DOCUMENT_SIGNING_SECRET"),
		docKey:     env.OptionalSecret("DOCUMENT_ENCRYPTION_KEY"),
		otpKey:     env.OptionalSecret("OTP_AES_KEY"),
		baseDir:    env.String("STORAGE_BASE_DIR", "./data/documents"),
		baseURL:    env.String("STORAGE_BASE_URL", "/api/v1"),
		resendKey:  env.Secret("RESEND_API_KEY"),
		resendFrom: env.String("RESEND_FROM_EMAIL", ""),
		peerURLs: map[string]string{
			"user-service":         env.String("USER_SERVICE_URL", "https://user-service:3003"),
			"notification-service": env.String("NOTIFICATION_SERVICE_URL", "https://notification-service:3004"),
			"chat-service":         env.String("CHAT_SERVICE_URL", "https://chat-service:3001"),
			"api-gateway":          env.String("GATEWAY_INTERNAL_URL", "https://api-gateway:8080"),
		},
		internalCallers: env.List("INTERNAL_CALLERS", handlers.CallerUser, handlers.CallerNotification, handlers.CallerChat, handlers.CallerConsole),
		reviewCallers:   env.List("REVIEWER_CALLERS", handlers.CallerConsole),
		legacy:          env.OptionalSecret("LEGACY_INTERNAL_TOKEN"),
		accessTTL:       env.Duration("ACCESS_TTL", 24*time.Hour),
		// APP_ENV=local answers OTP codes in the response (dev_otp). A
		// production instance has a CloudWatch log group; the two are never
		// valid together.
		local: strings.EqualFold(cfg.AppEnv, "local"),
	}
	if st.resendFrom == "" {
		env.Check(errors.New("config: RESEND_FROM_EMAIL is required"))
	}
	env.Check(checkDocumentKey(st.docKey, cfg.Dev))
	if st.local && env.String("CLOUDWATCH_LOG_GROUP", "") != "" {
		env.Check(errors.New("config: refusing to start with APP_ENV=local while CLOUDWATCH_LOG_GROUP is set (production telemetry and dev_otp exposure are mutually exclusive)"))
	}
	for name, base := range st.peerURLs {
		_, err := svcclient.New(svcclient.Options{Name: name, BaseURL: base})
		env.Check(err)
	}
	var err error
	st.restoreKeys, err = restoreKeySettings(env.String("RESTORE_KEY_RP_ID", ""), env.List("RESTORE_KEY_ORIGINS"))
	env.Check(err)
	st.cipher, err = otpcrypto.NewCipher(st.otpKey, cfg.AppEnv)
	env.Check(err)
	st.keys, st.signing = jwt.SigningKeysFromEnv(env, jwt.EnvOptions{Logger: log})
	return st
}

// restoreKeySettings checks RESTORE_KEY_RP_ID (a domain we own, which can never
// change: existing keys are tied to it) and RESTORE_KEY_ORIGINS (the signing
// certificates of our apps). Both empty leaves the restore keys off.
func restoreKeySettings(rpID string, origins []string) (restorekey.Verifier, error) {
	rpID = strings.TrimSpace(rpID)
	for _, o := range origins {
		if err := restorekey.ParseOrigin(o); err != nil {
			return restorekey.Verifier{}, fmt.Errorf("config: RESTORE_KEY_ORIGINS: %q: %w", o, err)
		}
	}
	if (rpID == "") != (len(origins) == 0) {
		return restorekey.Verifier{}, errors.New("config: RESTORE_KEY_RP_ID and RESTORE_KEY_ORIGINS must be set together")
	}
	if strings.ContainsAny(rpID, ":/ ") {
		return restorekey.Verifier{}, errors.New("config: RESTORE_KEY_RP_ID must be a bare domain, without scheme or port")
	}
	return restorekey.Verifier{RPID: rpID, Origins: origins}, nil
}

// checkDocumentKey is the rule for DOCUMENT_ENCRYPTION_KEY outside dev: 64 hex
// characters, and not the published one.
func checkDocumentKey(key string, dev bool) error {
	switch {
	case dev:
		return nil
	case key == "":
		return errors.New("config: DOCUMENT_ENCRYPTION_KEY is required outside dev")
	case strings.EqualFold(key, devDocumentEncryptionKey):
		return errors.New("config: refusing to start: DOCUMENT_ENCRYPTION_KEY is the published development key; generate a unique key (openssl rand -hex 32) before deploying outside local/test")
	}
	if raw, err := hex.DecodeString(key); err != nil || len(raw) != 32 {
		return errors.New("config: DOCUMENT_ENCRYPTION_KEY must be 64 hex characters (32 bytes)")
	}
	return nil
}

func setup(s *service.Service, db *gomongo.Database) error {
	st := loadSettings(s.Env, s.Config, s.Log)
	if err := s.Env.Err(); err != nil {
		return err
	}
	if db == nil {
		return errors.New("auth-service needs MongoDB: set MONGO_URI")
	}

	tokens, err := jwt.New(jwt.Options{Keys: st.keys, Store: s.KV, Events: s.PubSub, AccessTTL: st.accessTTL, Dev: s.Config.Dev, Logger: s.Log})
	if err != nil {
		return err
	}
	if st.otpKey == "" {
		s.Log.Warn("OTP_AES_KEY not set: using an ephemeral key (codes do not survive a restart)")
	}
	ctx, cancel := context.WithTimeout(s.Context(), 15*time.Second)
	defer cancel()
	users, err := store.NewMongoDB(ctx, db, st.cipher)
	if err != nil {
		return err
	}
	users.StartOTPCleanup(s.Context(), time.Minute)
	docs, err := storage.NewLocalStorage(st.baseDir, st.baseURL, st.docSecret, st.docKey, s.Config.AppEnv)
	if err != nil {
		return err
	}

	peers := map[string]*svcclient.Client{}
	for name, url := range st.peerURLs {
		c, err := svcclient.New(svcclient.Options{Name: name, BaseURL: url, TLS: s.ClientTLS})
		if err != nil {
			return err
		}
		peers[name] = c
	}

	var erase handlers.EraseClients
	for name, c := range map[string]**svcclient.Client{"user-service": &erase.User, "notification-service": &erase.Notification, "chat-service": &erase.Chat} {
		*c, err = svcclient.New(svcclient.Options{Name: name, BaseURL: st.peerURLs[name], TLS: s.ClientTLS, AttemptTimeout: handlers.AccountEraseCallTimeout})
		if err != nil {
			return err
		}
	}

	a := handlers.NewAuth(handlers.Config{
		Store: users, Dispatcher: otp.NewResendDispatcher(st.resendKey, st.resendFrom, s.Log), Storage: docs,
		Tokens: tokens, Limits: s.Limits, Log: s.Log, Audit: s.Audit, Local: st.local,
		GatewayIdentity: s.Config.GatewayIdentity, InternalCallers: st.internalCallers, ReviewerCallers: st.reviewCallers,
		User: peers["user-service"], Notification: peers["notification-service"], Chat: peers["chat-service"], Gateway: peers["api-gateway"],
		Erase:       erase,
		RestoreKeys: st.restoreKeys, RestoreChallenges: s.KV,
		LegacyInternalToken: st.legacy,
	})
	a.RegisterRoutes(s)
	purge := a.StartAccountPurge(s.Context(), time.Hour)
	// The purge uses the database: let the run that is being cancelled end
	// before the database closes.
	s.OnShutdown(func(ctx context.Context) error {
		select {
		case <-purge:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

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
	if st.signing != nil {
		s.Handle("GET /internal/jwks", s.ServicesOnly()(st.signing.JWKSHandler()))
	}
	return nil
}

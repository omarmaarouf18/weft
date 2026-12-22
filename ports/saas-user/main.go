// Command saas-user is saas-core's user-service rebuilt on weft: the service
// marketplace, jobs and their lifecycle (booking, price negotiation,
// dispatch cascade, completion, cancellation), the wallet, the transaction
// ledger and payouts, subscriptions, ratings, courier locations, geo lookups
// and the reviewer console's admin views.
//
// The HTTP contract and the MongoDB collections (services, jobs, wallets,
// transaction_ledger, platform_config, subscriptions, ratings,
// payout_requests, employee_locations, admin_audit) are those of the
// original service, so it can replace it in place. Differences are listed in
// docs/ports/saas-user.md.
//
// Environment (in addition to the kit's):
//
//	JWT_PUBLIC_KEYS or JWT_JWKS_URL   the keys that verify access tokens (auth-service's, https://auth-service:<port>/internal/jwks)
//	AUTH_SERVICE_URL, CHAT_SERVICE_URL, NOTIFICATION_SERVICE_URL   peers (defaults https://auth-service:3002, :3001, :3004)
//	INTERNAL_CALLERS          certificate names allowed on the internal routes (default auth-service,chat-service,notification-service,reviewer-console)
//	REVIEWER_CALLERS          certificate names allowed to relay reviewer requests (default reviewer-console)
//	LEGACY_INTERNAL_TOKEN     optional: sent as X-Internal-Token to peers that are still the original services
//	DIGITAL_PAYMENTS_ENABLED  non-COD payment methods (default false; ELECTRONIC_PAYMENTS_ENABLED is the deprecated name)
//	ALLOW_TEST_PAYMENT_BYPASS dev only (refused outside local/test)
//	STORAGE_BASE_DIR, STORAGE_BASE_URL   where service photos are stored (default ./data/service_photos) and the URL prefix of their links (default /api/v1)
//	DOCUMENT_ENCRYPTION_KEY   AES-256 key of the stored photos (hex; required outside dev; the published development key is refused)
//	PHOTO_SIGNING_SECRET      signs the photo links (the original used JWT_SECRET)
//	GOOGLE_MAPS_SERVER_KEY    optional: geo endpoints answer 503 geo_unavailable without it
//	SEED_DEMO_DATA            "true" seeds demo services and courier locations
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	weftconfig "github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/handlers"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("user-service", func(s *service.Service) error { return setup(s, db.Database()) },
		append(serviceOptions(),
			service.With(redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapLimits, redis.CapPubSub)), db))...)
}

// serviceOptions is how the kit is told what kind of service this is.
func serviceOptions() []service.Option {
	return []service.Option{
		service.WithoutBus(),
		// Service photos carry up to 10 MiB; everything else 1 MiB.
		service.WithLargeBodies("/users/services/photo"),
		// -check-env validates the service's own variables too.
		service.WithConfigCheck(func(env *weftconfig.Env, cfg service.Config) {
			loadSettings(env, cfg, slog.New(slog.DiscardHandler))
			jwt.VerifierKeysFromEnv(env, jwt.EnvOptions{})
		}),
	}
}

// checkBypass refuses the test payment bypass outside local and test.
func checkBypass(bypass, dev bool) error {
	if bypass && !dev {
		return errors.New("config: ALLOW_TEST_PAYMENT_BYPASS=true is only allowed with APP_ENV=local or test")
	}
	return nil
}

// settings are the service's own variables. The token keys are read by the
// kit (TokenVerifier).
type settings struct {
	cfg                              *config.Config
	internalCallers, reviewerCallers []string
	legacy                           string
	seed                             bool
}

// loadSettings reads and checks the service's own variables. It connects to
// nothing, so -check-env and start-up run the same code. log gets the
// warnings about settings that are accepted but degrade the service.
func loadSettings(env *weftconfig.Env, c service.Config, log *slog.Logger) settings {
	authURL := env.String("AUTH_SERVICE_URL", "https://auth-service:3002")
	chatURL := env.String("CHAT_SERVICE_URL", "https://chat-service:3001")
	notificationURL := env.String("NOTIFICATION_SERVICE_URL", "https://notification-service:3004")
	internal := env.List("INTERNAL_CALLERS", handlers.CallerAuth, handlers.CallerChat, handlers.CallerNotification, handlers.CallerConsole)
	reviewers := env.List("REVIEWER_CALLERS", handlers.CallerConsole)
	legacy := env.OptionalSecret("LEGACY_INTERNAL_TOKEN")

	digital := env.Bool("DIGITAL_PAYMENTS_ENABLED", false)
	if old := strings.ToLower(strings.TrimSpace(env.String("ELECTRONIC_PAYMENTS_ENABLED", ""))); old != "" {
		var oldVal bool
		switch old {
		case "true", "1":
			oldVal = true
		case "false", "0":
		default:
			env.Check(errors.New("config: ELECTRONIC_PAYMENTS_ENABLED must be true or false"))
		}
		switch {
		case env.String("DIGITAL_PAYMENTS_ENABLED", "") == "":
			digital = oldVal
			log.Warn("ELECTRONIC_PAYMENTS_ENABLED is deprecated; use DIGITAL_PAYMENTS_ENABLED")
		case oldVal != digital:
			env.Check(errors.New("config: DIGITAL_PAYMENTS_ENABLED and the deprecated ELECTRONIC_PAYMENTS_ENABLED disagree; remove ELECTRONIC_PAYMENTS_ENABLED"))
		}
	}
	bypass := env.Bool("ALLOW_TEST_PAYMENT_BYPASS", false)
	env.Check(checkBypass(bypass, c.Dev))

	docKey := env.OptionalSecret("DOCUMENT_ENCRYPTION_KEY")
	if !c.Dev {
		switch {
		case docKey == config.DevDocumentEncryptionKey:
			env.Check(errors.New("config: refusing to start: DOCUMENT_ENCRYPTION_KEY is the published development key; generate a unique key (openssl rand -hex 32) before deploying outside local/test"))
		default:
			if err := config.ValidateDocumentEncryptionKey(docKey); err != nil {
				env.Check(fmt.Errorf("config: %v; service photos cannot be stored encrypted", err))
			}
		}
	} else if err := config.ValidateDocumentEncryptionKey(docKey); err != nil {
		log.Warn("service photo upload and read will answer 503 photo_storage_unavailable", "reason", err.Error())
	}
	photoSecret := env.Secret("PHOTO_SIGNING_SECRET")
	cfg := &config.Config{
		AppEnv:                 c.AppEnv,
		AllowTestPaymentBypass: bypass,
		DigitalPaymentsEnabled: digital,
		AuthServiceURL:         authURL,
		ChatServiceURL:         chatURL,
		NotificationServiceURL: notificationURL,
		StorageBaseDir:         env.String("STORAGE_BASE_DIR", "./data/service_photos"),
		StorageBaseURL:         env.String("STORAGE_BASE_URL", "/api/v1"),
		DocumentEncryptionKey:  docKey,
		PhotoSigningSecret:     photoSecret,
		GoogleMapsServerKey:    strings.TrimSpace(env.OptionalSecret("GOOGLE_MAPS_SERVER_KEY")),
	}
	seed := env.Bool("SEED_DEMO_DATA", false)
	if seed && !c.Dev {
		log.Warn("SEED_DEMO_DATA is set outside dev: demo services and courier locations will be seeded")
	}
	for name, base := range map[string]string{"auth-service": authURL, "chat-service": chatURL, "notification-service": notificationURL} {
		_, err := svcclient.New(svcclient.Options{Name: name, BaseURL: base})
		env.Check(err)
	}
	return settings{cfg: cfg, internalCallers: internal, reviewerCallers: reviewers, legacy: legacy, seed: seed}
}

func setup(s *service.Service, db *gomongo.Database) error {
	st := loadSettings(s.Env, s.Config, s.Log)
	cfg := st.cfg
	tokens, err := s.TokenVerifier()
	if err != nil {
		return err
	}
	if err := s.Env.Err(); err != nil {
		return err
	}
	if db == nil {
		return errors.New("user-service needs MongoDB: set MONGO_URI")
	}

	peers := map[string]*svcclient.Client{}
	for name, url := range map[string]string{"auth-service": cfg.AuthServiceURL, "chat-service": cfg.ChatServiceURL, "notification-service": cfg.NotificationServiceURL} {
		c, err := svcclient.New(svcclient.Options{Name: name, BaseURL: url, TLS: s.ClientTLS})
		if err != nil {
			return err
		}
		peers[name] = c
	}

	ctx, cancel := context.WithTimeout(s.Context(), 15*time.Second)
	defer cancel()
	users, err := store.NewMongoDB(ctx, db, st.seed)
	if err != nil {
		return err
	}

	u := handlers.NewUserService(handlers.Deps{
		Store: users, Config: cfg, KV: s.KV, Limits: s.Limits, Tokens: tokens, Audit: s.Audit, Log: s.Log,
		GatewayIdentity: s.Config.GatewayIdentity, InternalCallers: st.internalCallers, ReviewerCallers: st.reviewerCallers,
		Auth: peers["auth-service"], Chat: peers["chat-service"], Notification: peers["notification-service"],
		LegacyInternalToken: st.legacy,
	})
	s.OnShutdown(func(context.Context) error { u.Close(); return nil })
	u.RegisterRoutes(s)

	// Minimal status only: no environment details for unauthenticated callers.
	s.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "storage": "mongodb"})
	})
	s.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"service": "user-service", "version": "0.2.0", "storage": "mongodb"})
	})
	return nil
}

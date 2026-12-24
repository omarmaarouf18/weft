// Command auth is passwordless sign-in with one-time codes by email or SMS.
//
//	POST /auth/otp/request   {"channel":"email"|"phone","destination":"..."}      -> 202
//	POST /auth/otp/verify    {"channel","destination","code","client"}            -> tokens
//	POST /auth/refresh       {"refresh_token"}                                    -> new tokens (rotation)
//	POST /auth/logout        Bearer + optional {"refresh_token"}                  -> 204
//	GET  /auth/me            Bearer                                               -> user
//	GET  /auth/.well-known/jwks.json                                              -> public keys (JWKS)
//	GET  /internal/jwks                       (services)                          -> public keys (JWKS)
//	GET  /internal/users/{id}                 (service certificate)               -> user
//	POST /internal/users/{id}/revoke          (service certificate)               -> 204, signs the user out everywhere
//	POST /internal/users/{id}/role {"role"}   (service certificate)               -> 204
//
// Events: "users.created" {user_id, email, phone} when a user signs in for
// the first time. At least once: while the bus is unreachable the event stays
// recorded with the user and is published later.
//
// Environment (in addition to the kit's):
//
//	JWT_SIGNING_KEYS         "kid:base64(seed),..." Ed25519 keys, the first signs (generate: weft keys);
//	                         other services verify with the public halves (JWT_PUBLIC_KEYS or
//	                         JWT_JWKS_URL pointing at /internal/jwks). Random per process in dev.
//	JWT_ISSUER               iss claim of the tokens, also required by verifiers that set it (default none)
//	OTP_KEY                  keys the one-time-code hashes and signs the stored refresh records
//	                         (32+ bytes; random per process in dev)
//	INTERNAL_CALLERS         certificate names allowed on /internal/users/ (default: no other service)
//	ACCESS_TTL               access token lifetime (default 15m)
//	REFRESH_TTL              refresh token lifetime (default 720h)
//	OTP_CHANNELS             "email,phone" (default both)
//	OTP_TTL                  code lifetime (default 5m, at most 15m)
//	OTP_MAX_ATTEMPTS         wrong codes before the code is burned (default 5, at most 10)
//	DEFAULT_ROLE             role of new users (default "user")
//	EMAIL_PROVIDER           log | resend (log is dev only)
//	RESEND_API_KEY, EMAIL_FROM
//	SMS_PROVIDER             log | webhook (log is dev only)
//	SMS_WEBHOOK_URL, SMS_WEBHOOK_TOKEN
package main

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("auth", func(s *service.Service) error {
		a, err := build(s, db.Database())
		if err != nil {
			return err
		}
		a.routes(s)
		a.startOutbox(s)
		return nil
	}, service.BehindGateway(), service.With(redis.New(redis.Required()), db))
}

// refreshMargin keeps a revocation marker beyond REFRESH_TTL, so that it also
// outlives a refresh token stored by a request in flight at the revocation.
const refreshMargin = time.Hour

// The most OTP_TTL and OTP_MAX_ATTEMPTS may be set to.
const (
	maxOTPTTL      = 15 * time.Minute
	maxOTPAttempts = 10
)

// build reads configuration and wires the dependencies. Users live in db
// (nil: in memory, dev only); codes, refresh tokens and markers in the
// service's kv.Store; rate limits in its ratelimit.Store.
func build(s *service.Service, db *gomongo.Database) (*Auth, error) {
	env := s.Env
	cfg := Config{
		AccessTTL:   env.Duration("ACCESS_TTL", 15*time.Minute),
		RefreshTTL:  env.Duration("REFRESH_TTL", 30*24*time.Hour),
		OTPTTL:      env.Duration("OTP_TTL", 5*time.Minute),
		MaxAttempts: env.Int("OTP_MAX_ATTEMPTS", 5),
		DefaultRole: env.String("DEFAULT_ROLE", "user"),
		Channels:    env.List("OTP_CHANNELS", ChannelEmail, ChannelPhone),
	}
	for _, c := range cfg.Channels {
		if c != ChannelEmail && c != ChannelPhone {
			env.Check(errors.New("config: OTP_CHANNELS accepts only email and phone"))
		}
	}
	// A 6-digit code is only safe with few tries in a short time.
	if cfg.OTPTTL <= 0 || cfg.OTPTTL > maxOTPTTL {
		env.Check(errors.New("config: OTP_TTL must be more than 0 and at most 15m"))
	}
	if cfg.MaxAttempts < 1 || cfg.MaxAttempts > maxOTPAttempts {
		env.Check(errors.New("config: OTP_MAX_ATTEMPTS must be between 1 and 10"))
	}
	keys, signing := jwt.SigningKeysFromEnv(env, jwt.EnvOptions{Logger: s.Log})
	otpSecret := env.OptionalSecret("OTP_KEY")
	if otpSecret == "" {
		if !env.Dev() {
			env.Check(errors.New("config: OTP_KEY is required outside dev"))
		} else {
			otpSecret = randomSecret()
			s.Log.Warn("auth: OTP_KEY unset, using a random dev key (pending codes and refresh tokens end with the process)")
		}
	}
	senders := map[string]Sender{}
	if slices.Contains(cfg.Channels, ChannelEmail) {
		senders[ChannelEmail] = emailSender(s)
	}
	if slices.Contains(cfg.Channels, ChannelPhone) {
		senders[ChannelPhone] = smsSender(s)
	}
	callers := internalCallers(s)
	if err := env.Err(); err != nil {
		return nil, err
	}

	jwtm, err := jwt.New(jwt.Options{Keys: keys, Issuer: env.String("JWT_ISSUER", ""), Store: s.KV, Events: s.PubSub, AccessTTL: cfg.AccessTTL, SessionTTL: cfg.RefreshTTL + refreshMargin, Dev: s.Config.Dev, Logger: s.Log})
	if err != nil {
		return nil, err
	}
	var users UserStore = NewMemoryUsers()
	if db != nil {
		mu, err := NewMongoUsers(s.Context(), db)
		if err != nil {
			return nil, err
		}
		users = mu
	}
	if s.KV == nil {
		return nil, errors.New("auth: no kv.Store (configure the redis driver)")
	}
	a := &Auth{
		cfg: cfg, jwt: jwtm, users: users, kv: storeKV{s.KV}, senders: senders,
		otpKey: deriveKey(otpSecret, "otp"), refreshMAC: deriveKey(otpSecret, "refresh"), tokenMAC: deriveKey(otpSecret, "refresh-token"), callers: callers, log: s.Log, svc: s, signing: signing,
		// A nil s.Limits (driver missing outside dev) makes these deny
		// every request: fail closed.
		destLimiter: ratelimit.NewRateLimiter(s.Limits, 5, 15*time.Minute, "auth:otp:dest"),
		ipLimiter:   ratelimit.NewRateLimiter(s.Limits, 30, 15*time.Minute, "auth:otp:ip"),
		// Twice the codes an address may request: every code can be tried, with
		// room for a typo, also by people behind one carrier address.
		verifyLimiter: ratelimit.NewRateLimiter(s.Limits, 60, 15*time.Minute, "auth:otp:verify-ip"),
		lockout:       ratelimit.NewAuthRateLimiter(s.Limits, "auth:otp:verify"),
		attempts:      s.Limits,
	}
	return a, nil
}

func (a *Auth) routes(s *service.Service) {
	jwtm := a.jwt
	user := auth.RequireUser(jwtm, auth.UserOptions{})
	internal := s.ServicesOnly(a.callers...) // INTERNAL_CALLERS: these routes change roles and end sessions
	s.HandleFunc("POST /auth/otp/request", a.requestOTP)
	s.HandleFunc("POST /auth/otp/verify", a.verifyOTP)
	s.HandleFunc("POST /auth/refresh", a.refresh)
	s.Handle("POST /auth/logout", user(http.HandlerFunc(a.logout)))
	s.Handle("GET /auth/me", user(http.HandlerFunc(a.me)))
	if a.signing != nil {
		// Public keys are not secret: the gateway can expose them to clients,
		// and services fetch them on the internal route (any service: each one verifies tokens).
		s.Handle("GET /auth/.well-known/jwks.json", a.signing.JWKSHandler())
		s.Handle("GET /internal/jwks", s.ServicesOnly()(a.signing.JWKSHandler()))
	}
	s.Handle("GET /internal/users/{id}", internal(http.HandlerFunc(a.internalUser)))
	s.Handle("POST /internal/users/{id}/revoke", internal(http.HandlerFunc(a.internalRevoke)))
	s.Handle("POST /internal/users/{id}/role", internal(http.HandlerFunc(a.internalRole)))
}

// internalCallers names the services INTERNAL_CALLERS allows on /internal/users/.
// Unset, it is this service's own name, so no other service gets in:
// an empty list would mean any service of the internal CA.
func internalCallers(s *service.Service) []string {
	names := s.Env.List("INTERNAL_CALLERS")
	if len(names) == 0 {
		if !s.Config.Dev {
			s.Log.Warn("INTERNAL_CALLERS unset: /internal/users/ refuses every other service")
		}
		return []string{s.Name}
	}
	if slices.Contains(names, s.Config.GatewayIdentity) {
		s.Env.Check(errors.New("config: INTERNAL_CALLERS must not name the gateway, which carries public traffic"))
	}
	return names
}

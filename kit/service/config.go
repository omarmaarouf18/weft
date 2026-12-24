package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// Config is the environment every service shares. Service-specific settings
// are read in setup through Service.Env; each driver reads its own (see the
// driver's package documentation).
//
//	APP_ENV            local | test | anything else = production
//	PORT               HTTP port (default 8080)
//	GRPC_PORT          gRPC port (default 9090; read by drivers/grpc)
//	ADMIN_PORT         probes and metrics of internet-facing services (default 9100)
//	HTTP_READ_TIMEOUT  bound on reading one request including its body (default 60s)
//	HTTP_WRITE_TIMEOUT close a client that accepts no data for this long (default 60s, 0 = never)
//	HTTP_MAX_CONNECTIONS  connections open at once per listener (default 0 = no limit)
//	TLS_CERT_PATH, TLS_KEY_PATH, TLS_CA_PATH   mTLS files (required outside dev)
//	GATEWAY_IDENTITY                           the gateway's certificate name (default "gateway")
//	LOG_LEVEL                                  debug | info | warn | error
//	SHUTDOWN_TIMEOUT                           graceful shutdown bound (default 20s)
//	DRAIN_DELAY                                wait after failing readiness before closing listeners (default 5s, 0 in dev)
type Config struct {
	Name            string
	AppEnv          string
	Dev             bool
	HTTPAddr        string
	GRPCAddr        string
	AdminAddr       string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	MaxConnections  int
	TLS             tlsx.Files
	GatewayIdentity string
	LogLevel        string
	ShutdownTimeout time.Duration
	DrainDelay      time.Duration
}

// LoadConfig reads Config for service name from env.
func LoadConfig(name string, env *config.Env) Config {
	c := Config{
		Name:            name,
		AppEnv:          env.AppEnv(),
		Dev:             env.Dev(),
		HTTPAddr:        ":" + env.String("PORT", "8080"),
		GRPCAddr:        ":" + env.String("GRPC_PORT", "9090"),
		AdminAddr:       ":" + env.String("ADMIN_PORT", "9100"),
		ReadTimeout:     env.Duration("HTTP_READ_TIMEOUT", 60*time.Second),
		WriteTimeout:    env.Duration("HTTP_WRITE_TIMEOUT", 60*time.Second),
		MaxConnections:  env.Int("HTTP_MAX_CONNECTIONS", 0),
		TLS:             tlsx.Files{Cert: env.String("TLS_CERT_PATH", ""), Key: env.String("TLS_KEY_PATH", ""), CA: env.String("TLS_CA_PATH", "")},
		GatewayIdentity: env.String("GATEWAY_IDENTITY", "gateway"),
		LogLevel:        env.String("LOG_LEVEL", "info"),
		ShutdownTimeout: env.Duration("SHUTDOWN_TIMEOUT", 20*time.Second),
	}
	def := 5 * time.Second
	if c.Dev {
		def = 0
	}
	c.DrainDelay = env.Duration("DRAIN_DELAY", def)
	if _, err := c.TLS.Mode(); err != nil {
		env.Check(err)
	}
	if c.WriteTimeout < 0 {
		env.Check(errors.New("config: HTTP_WRITE_TIMEOUT must not be negative (0 turns it off)"))
	}
	if c.MaxConnections < 0 {
		env.Check(errors.New("config: HTTP_MAX_CONNECTIONS must not be negative (0 means no limit)"))
	}
	checkRemoved(env)
	return c
}

// checkRemoved refuses settings of the authentication modes removed in v1
// (ADR 0010): a deployment that still sets one expects behaviour the kit no
// longer has, so the service stops at start-up, in dev too, instead of
// ignoring it. JWT_ALGORITHM is tolerated only as EdDSA, the one algorithm
// left. Errors name the variable and its replacement, never the value.
func checkRemoved(env *config.Env) {
	removed := []struct{ name, instead string }{
		{"JWT_SECRET", "tokens are Ed25519 only: JWT_SIGNING_KEYS on the issuer, JWT_PUBLIC_KEYS or JWT_JWKS_URL on verifiers"},
		{"GATEWAY_SECRET", "the gateway is identified by its certificate (GATEWAY_IDENTITY)"},
		{"INTERNAL_SERVICE_TOKEN", "services are identified by their certificates (ServicesOnly)"},
	}
	for _, v := range removed {
		if env.String(v.name, "") != "" {
			env.Check(fmt.Errorf("config: %s was removed in v1 (ADR 0010): %s", v.name, v.instead))
		}
	}
	if alg := env.String("JWT_ALGORITHM", ""); alg != "" && !strings.EqualFold(alg, "EdDSA") {
		env.Check(errors.New("config: JWT_ALGORITHM was removed in v1 (ADR 0010): tokens are Ed25519 only; unset it"))
	}
}

// EnvName turns a service name into the prefix of its address variables:
// "user-service" -> "USER_SERVICE".
func EnvName(service string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(service))
}

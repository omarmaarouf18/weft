package service

import (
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
//	GRPC_PORT          gRPC port (default 9090; used only when gRPC services are registered)
//	ADMIN_PORT         probes and metrics of internet-facing services (default 9100)
//	HTTP_READ_TIMEOUT  bound on reading one request including its body (default 60s)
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
	return c
}

// EnvName turns a service name into the prefix of its address variables:
// "user-service" -> "USER_SERVICE".
func EnvName(service string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(service))
}

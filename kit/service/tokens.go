package service

import (
	"net/http"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// HTTPClient is a plain HTTP client with the service's outbound TLS (mutual
// TLS outside dev) and a 10 s timeout, for calls that do not need
// svcclient's retries and breaker (fetching a key set, a health probe).
func (s *Service) HTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Transport: tlsx.Transport(t, s.ClientTLS), Timeout: 10 * time.Second}
}

// TokenVerifier builds the verifier of end-user access tokens for a service
// that does not issue them: keys from JWT_PUBLIC_KEYS or JWT_JWKS_URL
// (fetched over mutual TLS; see jwt.VerifierKeysFromEnv), revocation from
// s.KV, and revocation notices on s.PubSub. With JWT_ISSUER set, a token
// whose iss claim is not that value is refused, so two environments that share
// a key by mistake still do not accept each other's tokens. Configuration
// problems are returned together with the rest of s.Env's.
func (s *Service) TokenVerifier() (*jwt.Manager, error) {
	keys := jwt.VerifierKeysFromEnv(s.Env, jwt.EnvOptions{HTTPClient: s.HTTPClient(), Logger: s.Log})
	issuer := s.Env.String("JWT_ISSUER", "")
	if err := s.Env.Err(); err != nil {
		return nil, err
	}
	return jwt.New(jwt.Options{Keys: keys, Issuer: issuer, Store: s.KV, Events: s.PubSub, Dev: s.Config.Dev, Logger: s.Log})
}

// ServicesOnly guards routes for other services (put them under /internal/,
// which the gateway never forwards). Callers are identified by their
// verified certificate; allow names the services that may call, none means
// any service of the internal CA except the gateway. Outside dev a caller
// without a certificate is refused (401). In dev (APP_ENV=local|test), where
// services talk plain HTTP, a caller without a certificate is let through
// unnamed; the gateway still never forwards /internal/ paths. The caller's
// name is auth.ServiceFrom(ctx).
func (s *Service) ServicesOnly(allow ...string) httpx.Middleware {
	return auth.ServicesOnly(auth.ServiceOptions{
		Allow: allow, Deny: []string{s.Config.GatewayIdentity},
		AllowWithoutCertificate: s.Config.Dev,
	})
}

package jwt

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/omarmaarouf18/weft/kit/config"
)

// EnvOptions configures SigningKeysFromEnv and VerifierKeysFromEnv.
type EnvOptions struct {
	// HTTPClient fetches JWT_JWKS_URL; give it the service's mTLS settings.
	HTTPClient *http.Client
	// Header is sent with every JWKS fetch (optional; the fetch is
	// authenticated by the HTTPClient's mTLS certificate).
	Header http.Header
	Logger *slog.Logger
}

// SigningKeysFromEnv returns the issuer's keys:
//
//	JWT_SIGNING_KEYS   "kid:base64(32-byte seed),..." (secret; the first signs)
//
// In dev without JWT_SIGNING_KEYS a random key is generated (tokens do not
// survive a restart). The *SigningKeys result serves the JWKS. Problems are
// reported through env.
func SigningKeysFromEnv(env *config.Env, o EnvOptions) (Keys, *SigningKeys) {
	raw := env.OptionalSecret("JWT_SIGNING_KEYS")
	if raw == "" {
		if !env.Dev() {
			env.Check(errors.New("config: JWT_SIGNING_KEYS is required outside dev (generate with: weft keys)"))
			return nil, nil
		}
		k, err := GenerateSigningKey("dev")
		if err != nil {
			env.Check(err)
			return nil, nil
		}
		logger(o).Warn("jwt: JWT_SIGNING_KEYS unset, using a random dev key (tokens end with the process)")
		sk, _ := NewSigningKeys(k)
		return sk, sk
	}
	sk, err := ParseSigningKeys(raw)
	if err != nil {
		env.Check(errors.New("config: JWT_SIGNING_KEYS: " + strings.TrimPrefix(err.Error(), "jwt: ")))
		return nil, nil
	}
	return sk, sk
}

// VerifierKeysFromEnv returns the keys of a service that only verifies:
//
//	JWT_PUBLIC_KEYS  "kid:base64(public key),..."  fixed keys, no network
//	JWT_JWKS_URL     the issuer's key set, fetched and refreshed
//
// Exactly one of JWT_PUBLIC_KEYS and JWT_JWKS_URL is required (in dev too:
// a verifier has nothing to fall back to). Problems are reported through env.
func VerifierKeysFromEnv(env *config.Env, o EnvOptions) Keys {
	pub := env.String("JWT_PUBLIC_KEYS", "")
	url := env.String("JWT_JWKS_URL", "")
	switch {
	case pub != "" && url != "":
		env.Check(errors.New("config: set JWT_PUBLIC_KEYS or JWT_JWKS_URL, not both"))
	case pub != "":
		k, err := ParsePublicKeys(pub)
		if err != nil {
			env.Check(errors.New("config: JWT_PUBLIC_KEYS: " + strings.TrimPrefix(err.Error(), "jwt: ")))
			return nil
		}
		return k
	case url != "":
		if !env.Dev() && !strings.HasPrefix(url, "https://") {
			env.Check(errors.New("config: JWT_JWKS_URL must be https outside dev"))
			return nil
		}
		k, err := NewRemoteKeys(RemoteOptions{URL: url, Client: o.HTTPClient, Header: o.Header})
		if err != nil {
			env.Check(err)
			return nil
		}
		return k
	default:
		env.Check(errors.New("config: JWT_PUBLIC_KEYS or JWT_JWKS_URL is required"))
	}
	return nil
}

func logger(o EnvOptions) *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

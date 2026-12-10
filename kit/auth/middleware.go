// Package auth holds the request-level trust checks shared by services:
// who may call (the gateway, named services) and which end user is calling
// (JWT with role checks).
//
// Services identify each other by their mutual-TLS certificates (see
// tlsx.PeerName); no shared-header authentication fallback is supported.
package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

type ctxKey int

const (
	claimsKey ctxKey = iota
	serviceKey
)

// ServiceFrom is the calling service's name as ServicesOnly or FromGateway
// verified it from its certificate, or "" (no certificate, dev).
func ServiceFrom(ctx context.Context) string {
	s, _ := ctx.Value(serviceKey).(string)
	return s
}

// WithClaims stores claims in ctx.
func WithClaims(ctx context.Context, c *jwt.Claims) context.Context {
	return context.WithValue(ctx, claimsKey, c)
}

// ClaimsFrom returns the claims stored by RequireUser, or nil.
func ClaimsFrom(ctx context.Context) *jwt.Claims {
	c, _ := ctx.Value(claimsKey).(*jwt.Claims)
	return c
}

// ServiceOptions configures ServicesOnly.
type ServiceOptions struct {
	// Allow lists the services that may call (certificate names). Empty
	// means any service with a certificate from the internal CA, except
	// those in Deny.
	Allow []string
	// Deny lists names refused even when Allow is empty (the gateway: a
	// route for services must not be reachable through it, even if the
	// gateway is compromised). A name in Allow wins.
	Deny []string
	// AllowWithoutCertificate lets callers without a verified certificate
	// through, unnamed (ServiceFrom returns ""). It exists for dev, where
	// services talk plain HTTP: set it only when config.Env.Dev() is true,
	// as Service.ServicesOnly does. The zero value refuses such callers
	// with 401, so a ServiceOptions built by hand fails closed.
	AllowWithoutCertificate bool
}

// ServicesOnly lets only other services call, identified by their verified
// client certificate: 403 when the name is not allowed, 401 without a
// certificate unless AllowWithoutCertificate (dev) is set. The caller's name
// is available to the handler through ServiceFrom.
func ServicesOnly(o ServiceOptions) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := tlsx.PeerName(r.TLS)
			if name == "" {
				if !o.AllowWithoutCertificate {
					httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			allowed := slices.Contains(o.Allow, name) || (len(o.Allow) == 0 && !slices.Contains(o.Deny, name))
			if !allowed {
				httpx.WriteSafeError(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), serviceKey, name)))
		})
	}
}

// GatewayOptions configures FromGateway.
type GatewayOptions struct {
	// Identity is the gateway's certificate name (default "gateway").
	Identity string
	// RequireCertificate refuses requests without a verified certificate
	// (outside dev).
	RequireCertificate bool
	// Skip lists path prefixes guarded otherwise (/internal/, probes).
	Skip []string
}

// FromGateway lets public routes be reached only through the gateway: the
// caller's verified certificate must name the gateway. A caller without a
// certificate is refused when RequireCertificate is set (outside dev) and
// let through otherwise (dev, plain HTTP).
func FromGateway(o GatewayOptions) httpx.Middleware {
	if o.Identity == "" {
		o.Identity = "gateway"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, p := range o.Skip {
				if strings.HasPrefix(r.URL.Path, p) {
					next.ServeHTTP(w, r)
					return
				}
			}
			name := tlsx.PeerName(r.TLS)
			switch {
			case name != "":
				if name != o.Identity {
					httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
					return
				}
			case o.RequireCertificate:
				httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// UserOptions tunes RequireUser.
type UserOptions struct {
	// AllowQueryToken accepts ?token= when no Authorization header is sent
	// (EventSource/WebSocket clients that cannot set headers). The query
	// string must never be logged.
	AllowQueryToken bool
	// Roles, when non-empty, restricts access to these roles.
	Roles []string
}

// RequireUser verifies the bearer token, applies role checks and stores the
// claims in the request context.
func RequireUser(m *jwt.Manager, o UserOptions) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok := httpx.BearerToken(r)
			if tok == "" && o.AllowQueryToken {
				tok = r.URL.Query().Get("token")
			}
			if tok == "" {
				httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
				return
			}
			c, err := m.Verify(r.Context(), tok)
			if err != nil {
				code := httpx.ErrCodeInvalidToken
				if !errors.Is(err, jwt.ErrInvalidToken) && !errors.Is(err, jwt.ErrExpiredToken) &&
					!errors.Is(err, jwt.ErrTokenRevoked) && !errors.Is(err, jwt.ErrSessionRevoked) {
					// Revocation store unreachable: the client did nothing wrong.
					httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
					return
				}
				httpx.WriteSafeError(w, r, http.StatusUnauthorized, code, "invalid or expired token", nil)
				return
			}
			if len(o.Roles) > 0 && !slices.Contains(o.Roles, c.Role) {
				httpx.WriteSafeError(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), c)))
		})
	}
}

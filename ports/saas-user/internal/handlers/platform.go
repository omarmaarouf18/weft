package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
)

// peerClient calls another service. Handlers build the request with the
// peer's configured base URL; Do sends it through the kit's service client
// (mutual TLS, retries of GET, circuit breaker), and adds X-Internal-Token
// when a legacy token is configured, for peers that are still the original
// services.
type peerClient struct {
	c      *svcclient.Client
	legacy string
}

func newPeerClient(c *svcclient.Client, legacy string) *peerClient {
	if c == nil {
		return nil
	}
	return &peerClient{c: c, legacy: legacy}
}

// Do sends req to the peer. Only the path and query of req are used; the
// host is the peer's.
func (p *peerClient) Do(req *http.Request) (*http.Response, error) {
	if p == nil || p.c == nil {
		return nil, errors.New("peer not configured")
	}
	out, err := p.c.NewRequest(req.Context(), req.Method, req.URL.RequestURI(), req.Body)
	if err != nil {
		return nil, err
	}
	for k, vs := range req.Header {
		out.Header[k] = slices.Clone(vs)
	}
	if p.legacy != "" {
		out.Header.Set("X-Internal-Token", p.legacy)
	}
	return p.c.Send(out)
}

// ship emits a security event.
func (u *UserService) ship(ctx context.Context, eventType, actorID, tenantID, detail, clientIP string) {
	if u == nil || u.audit == nil {
		return
	}
	u.audit.Emit(ctx, eventType, actorID, tenantID, detail, clientIP)
}

// peer is the service name in the caller's verified certificate, "" when it
// presented none (end users, anything on plain HTTP).
func (u *UserService) peer(r *http.Request) string { return tlsx.PeerName(r.TLS) }

func (u *UserService) peerIs(r *http.Request, names ...string) bool {
	p := u.peer(r)
	return p != "" && slices.Contains(names, p)
}

// isInternal reports whether the caller is a service allowed on the internal
// routes (the certificate names of INTERNAL_CALLERS). The api-gateway is
// never one: public traffic carries its certificate.
func (u *UserService) isInternal(r *http.Request) bool {
	p := u.peer(r)
	return p != "" && p != u.gatewayIdentity && slices.Contains(u.internalCallers, p)
}

// clientIP is the address of the client. X-Forwarded-For and X-Real-IP are
// believed only from the gateway's certificate; everyone else is the TCP peer.
func (u *UserService) clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	var ip string
	if u.gatewayIdentity != "" && u.peer(r) == u.gatewayIdentity {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			ip = strings.TrimSpace(strings.Split(xff, ",")[0])
		} else if rip := r.Header.Get("X-Real-IP"); rip != "" {
			ip = rip
		}
	}
	if ip == "" {
		ip = r.RemoteAddr
	}
	if strings.Contains(ip, "]") {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
		ip = strings.Trim(ip, "[]")
	} else if strings.Count(ip, ":") == 1 {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
	}
	return ip
}

func (u *UserService) resolveClaims(ctx context.Context, tokenStr string) (*jwt.Claims, error) {
	if u.tokens == nil {
		return nil, errors.New("invalid or missing token: no token verifier")
	}
	claims, err := u.tokens.Verify(ctx, tokenStr)
	if err != nil {
		return nil, fmt.Errorf("invalid or missing token: %w", err)
	}
	return claims, nil
}

func (u *UserService) resolveTokenWithRole(ctx context.Context, tokenStr string, allowedRoles ...string) (string, error) {
	claims, err := u.resolveClaims(ctx, tokenStr)
	if err != nil {
		return "", err
	}
	if len(allowedRoles) > 0 {
		matched := false
		for _, role := range allowedRoles {
			if claims.Role == role {
				matched = true
				break
			}
		}
		if !matched {
			return "", fmt.Errorf("role mismatch: claim role %q not in allowed roles %v", claims.Role, allowedRoles)
		}
	}
	return claims.UserID, nil
}

// idempotencyPendingValue marks a reserved-but-incomplete idempotency slot.
const idempotencyPendingValue = "__pending__"

const idempotencyTTL = 24 * time.Hour

// idempotencyPolicy lets exactly one caller reserve a slot per day: the first
// event of the window is allowed, every later one is refused. It is the
// atomic "set if absent" that the key-value store does not offer.
var idempotencyPolicy = ratelimit.Policy{Limit: 1, Window: idempotencyTTL, Lockout: idempotencyTTL}

// reserve claims slot (a key in the idempotency namespace) and reports what
// the caller must do:
//   - replay != "": a completed request already exists under the key; serve it.
//   - conflict:     another identical request holds a pending reservation.
//   - otherwise the caller owns the slot and must save or release it.
//
// A store failure degrades to non-idempotent operation (logged), as the
// original service did when Redis was unavailable.
func (u *UserService) reserve(slot string) (replay string, conflict bool) {
	if u.kv == nil || u.limits == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if v, found, err := u.kv.Get(ctx, slot); err == nil && found && len(v) > 0 && string(v) != idempotencyPendingValue {
		return string(v), false
	}
	res, err := u.limits.Allow(ctx, slot, idempotencyPolicy)
	if err != nil {
		u.logf("[WARN] idempotency reservation unavailable, proceeding without dedupe: %v", err)
		return "", false
	}
	if res.Locked {
		if v, found, err := u.kv.Get(ctx, slot); err == nil && found && len(v) > 0 && string(v) != idempotencyPendingValue {
			return string(v), false // lost the race but the winner already finished
		}
		return "", true // genuine concurrent in-flight duplicate
	}
	return "", false
}

// save records the completed result under slot.
func (u *UserService) save(slot, value string) error {
	if u.kv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return u.kv.Set(ctx, slot, []byte(value), idempotencyTTL)
}

// release drops slot after a failure that persisted nothing.
func (u *UserService) release(slot string) {
	if u.kv == nil || u.limits == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = u.kv.Delete(ctx, slot)
	_ = u.limits.Reset(ctx, slot)
}

func (u *UserService) logf(format string, args ...any) { logsafe.Printf(format, args...) }

// Certificate names of the services that call user-service.
const (
	CallerAuth         = "auth-service"
	CallerChat         = "chat-service"
	CallerNotification = "notification-service"
	CallerConsole      = "reviewer-console"
)

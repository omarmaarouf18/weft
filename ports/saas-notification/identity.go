package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/svcclient"
)

var (
	// errUnauthenticated: the credential is missing, invalid, expired,
	// revoked, or belongs to an inactive user.
	errUnauthenticated = errors.New("unauthenticated")
	// errUnavailable: a dependency needed to decide (auth-service, the
	// revocation store) could not answer. Callers fail closed with 503.
	errUnavailable = errors.New("authentication temporarily unavailable")
)

// Principal is an authenticated end user.
type Principal struct {
	UserID   string
	TenantID string
	Role     Role
	// claims lets a long stream re-check revocation.
	claims *jwt.Claims
}

// Identity resolves user access tokens: the signature, expiry and
// revocation are checked locally, then auth-service must still know the
// user as active (it also supplies the role and the tenant, which the token
// does not carry).
type Identity struct {
	jwt    *jwt.Manager
	auth   *svcclient.Client
	active *userCache
}

type authUser struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	TenantID string `json:"tenant_id"`
	IsActive bool   `json:"is_active"`
}

// Resolve authenticates a user access token.
func (id *Identity) Resolve(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, errUnauthenticated
	}
	c, err := id.jwt.Verify(ctx, token)
	switch {
	case err == nil:
	case errors.Is(err, jwt.ErrInvalidToken), errors.Is(err, jwt.ErrExpiredToken),
		errors.Is(err, jwt.ErrTokenRevoked), errors.Is(err, jwt.ErrSessionRevoked):
		return Principal{}, errUnauthenticated
	default:
		return Principal{}, errUnavailable // revocation store unreachable
	}
	u, err := id.user(ctx, c.UserID)
	if err != nil {
		return Principal{}, err
	}
	return Principal{UserID: u.ID, TenantID: u.TenantID, Role: roleOf(u.Role), claims: c}, nil
}

// Revoked reports whether p's token was revoked since it was verified, or
// whether that could not be decided (fail closed).
func (id *Identity) Revoked(ctx context.Context, p Principal) bool {
	return p.claims == nil || id.jwt.CheckRevocation(ctx, p.claims) != nil
}

// user returns the active user, through a short cache so reconnect storms do
// not hammer auth-service.
func (id *Identity) user(ctx context.Context, userID string) (authUser, error) {
	if u, ok := id.active.get(userID); ok {
		return u, nil
	}
	var u authUser
	err := id.auth.Get(ctx, "/auth/user?id="+url.QueryEscape(userID), &u)
	switch st := svcclient.StatusOf(err); {
	case err == nil && u.ID != "" && u.IsActive:
		id.active.put(userID, u)
		return u, nil
	case err == nil, st == http.StatusNotFound, st == http.StatusForbidden, st == http.StatusUnauthorized:
		return authUser{}, errUnauthenticated
	default:
		return authUser{}, errUnavailable
	}
}

// Reviewer is a reviewer-console operator.
type Reviewer struct{ ID, Name string }

// consoleClientIPHeader carries the reviewer's browser address, set by the
// console. auth-service keys its per-address reviewer rate limit on it.
const consoleClientIPHeader = "X-Console-Client-IP"

// reviewer verifies a reviewer token at auth-service. clientIP is the
// reviewer's address as the console reported it, "" when it did not.
func (id *Identity) reviewer(ctx context.Context, token, clientIP string) (Reviewer, error) {
	if token == "" {
		return Reviewer{}, errUnauthenticated
	}
	req, err := id.auth.NewRequest(ctx, http.MethodGet, "/auth/reviewer/verify", nil)
	if err != nil {
		return Reviewer{}, errUnavailable
	}
	req.Header.Set("X-Reviewer-Token", token)
	if clientIP != "" {
		req.Header.Set(consoleClientIPHeader, clientIP)
	}
	resp, err := id.auth.Send(req)
	if err != nil {
		return Reviewer{}, errUnavailable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusNotFound:
		return Reviewer{}, errUnauthenticated
	case resp.StatusCode != http.StatusOK:
		return Reviewer{}, errUnavailable
	}
	var r struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := decodeJSON(resp.Body, &r); err != nil || r.ID == "" {
		return Reviewer{}, errUnavailable
	}
	return Reviewer{ID: r.ID, Name: r.Name}, nil
}

// userCache remembers active users for ttl, bounded to max entries.
type userCache struct {
	mu  sync.Mutex
	ttl time.Duration
	max int
	m   map[string]userEntry
}

type userEntry struct {
	u   authUser
	exp time.Time
}

func newUserCache(ttl time.Duration, max int) *userCache {
	return &userCache{ttl: ttl, max: max, m: map[string]userEntry{}}
}

func (c *userCache) get(id string) (authUser, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || time.Now().After(e.exp) {
		delete(c.m, id)
		return authUser{}, false
	}
	return e.u, true
}

func (c *userCache) put(id string, u authUser) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= c.max {
		now := time.Now()
		for k, e := range c.m {
			if now.After(e.exp) {
				delete(c.m, k)
			}
		}
		for k := range c.m { // still full: drop an arbitrary entry
			if len(c.m) < c.max {
				break
			}
			delete(c.m, k)
		}
	}
	c.m[id] = userEntry{u: u, exp: time.Now().Add(c.ttl)}
}

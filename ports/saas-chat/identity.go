package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// Caller kinds.
const (
	KindUser     = "user"
	KindAgent    = "agent"
	KindReviewer = "reviewer"
)

// Caller is an authenticated principal.
type Caller struct {
	ID   string
	Name string
	Kind string
	// Role is a user's role from the token, or a reviewer's staff level:
	// levelSupport, levelManager, levelAdmin or levelCustom.
	Role string
	// Permissions is what a levelCustom reviewer was given.
	Permissions []string
}

// Console staff levels (saas-core ADR-0033). levelCustom is not a level: the
// reviewer may do only what is in Caller.Permissions. Anything else a verify
// answer carries, nothing included, counts as support.
const (
	levelSupport = "support"
	levelManager = "manager"
	levelAdmin   = "admin"
	levelCustom  = "custom"
)

// What a reviewer can do with tickets, under saas-core's names.
const (
	ticketsView   = "tickets.view"
	ticketsReply  = "tickets.reply"  // accept, reply, resolve their own
	ticketsManage = "tickets.manage" // transfer, resolve any
)

// can reports whether c is a reviewer with one of the permissions above.
func (c Caller) can(permission string) bool {
	if c.Kind != KindReviewer {
		return false
	}
	switch c.Role {
	case levelManager, levelAdmin:
		return true
	case levelCustom:
		return slices.Contains(c.Permissions, permission)
	default:
		return permission != ticketsManage
	}
}

// errNoSuchStaff: no staff member with that id can sign in.
var errNoSuchStaff = errors.New("no such staff member")

var (
	// errUnauthenticated: the credential is missing, invalid, expired,
	// revoked, or belongs to an inactive user.
	errUnauthenticated = errors.New("unauthenticated")
	// errUnavailable: a dependency needed to decide (auth-service, the
	// revocation store) could not answer. Callers fail closed with 503.
	errUnavailable = errors.New("authentication temporarily unavailable")
)

// Identity resolves the three credential kinds the service accepts:
//
//   - user access tokens (JWT): verified locally (signature, expiry,
//     revocation), then the user must still be active in auth-service;
//   - support agent tokens: opaque, matched by digest in support_agents;
//   - reviewer tokens: opaque, verified by auth-service.
//
// A JWT-shaped token is only ever treated as a user token, so ordinary users
// never cost a reviewer lookup.
type Identity struct {
	jwt    *jwt.Manager
	store  Store
	auth   *svcclient.Client
	active *activeCache
}

func looksLikeJWT(token string) bool { return strings.Count(token, ".") == 2 }

// clientIPHeader names the end client to auth-service, which counts refused
// reviewer tokens per client and locks only the one that sent them.
const clientIPHeader = "X-Console-Client-IP"

// clientIP is the address of the person behind r, or "" when unknown. The
// reviewer console's backend names its browser's address in clientIPHeader;
// from any other caller that header is the internet's own and is ignored, and
// the address is the one the gateway put in X-Forwarded-For.
func clientIP(r *http.Request) string {
	ip := httpx.GetIP(r)
	if v := strings.TrimSpace(r.Header.Get(clientIPHeader)); v != "" && tlsx.PeerName(r.TLS) == callerConsole {
		ip = v
	}
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// Resolve authenticates token, sent by the client at clientIP.
func (id *Identity) Resolve(ctx context.Context, clientIP, token string) (Caller, error) {
	if token == "" {
		return Caller{}, errUnauthenticated
	}
	if looksLikeJWT(token) {
		return id.user(ctx, token)
	}
	if a, err := id.store.AgentByToken(ctx, token); err == nil {
		// Agents are operator identities without a profile.
		return Caller{ID: a.ID, Name: "Agent " + a.ID, Kind: KindAgent}, nil
	} else if !errors.Is(err, errNotFound) {
		return Caller{}, errUnavailable
	}
	c, err := id.reviewer(ctx, clientIP, token)
	if err == nil && !c.can(ticketsReply) {
		// In the chat a reviewer is the staff side of a ticket.
		return Caller{}, errUnauthenticated
	}
	return c, err
}

// Reviewer authenticates a reviewer token only (admin ticket routes).
func (id *Identity) Reviewer(ctx context.Context, clientIP, token string) (Caller, error) {
	if token == "" || looksLikeJWT(token) {
		return Caller{}, errUnauthenticated
	}
	return id.reviewer(ctx, clientIP, token)
}

func (id *Identity) user(ctx context.Context, token string) (Caller, error) {
	c, err := id.jwt.Verify(ctx, token)
	switch {
	case err == nil:
	case errors.Is(err, jwt.ErrInvalidToken), errors.Is(err, jwt.ErrExpiredToken),
		errors.Is(err, jwt.ErrTokenRevoked), errors.Is(err, jwt.ErrSessionRevoked):
		return Caller{}, errUnauthenticated
	default:
		return Caller{}, errUnavailable // revocation store unreachable
	}
	name, err := id.activeUser(ctx, c.UserID)
	if err != nil {
		return Caller{}, err
	}
	if name == "" {
		name = c.Email
	}
	if name == "" {
		name = c.UserID
	}
	return Caller{ID: c.UserID, Name: name, Kind: KindUser, Role: c.Role}, nil
}

type authUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	IsActive bool   `json:"is_active"`
}

// lookupUser asks auth-service for an active user. auth-service answers 200
// with is_active false for a frozen or suspended account, so the field
// decides; a record without it is refused.
func (id *Identity) lookupUser(ctx context.Context, userID string) (*authUser, error) {
	var u authUser
	err := id.auth.Get(ctx, "/auth/user?id="+url.QueryEscape(userID), &u)
	switch st := svcclient.StatusOf(err); {
	case err == nil && u.ID != "" && u.IsActive:
		return &u, nil
	case err == nil, st == http.StatusNotFound, st == http.StatusForbidden:
		return nil, errUnauthenticated
	default:
		return nil, errUnavailable
	}
}

// activeUser returns the username of an active user, using a short cache so
// reconnect storms do not hammer auth-service.
func (id *Identity) activeUser(ctx context.Context, userID string) (string, error) {
	if name, ok := id.active.get(userID); ok {
		return name, nil
	}
	u, err := id.lookupUser(ctx, userID)
	if err != nil {
		return "", err
	}
	id.active.put(userID, u.Username)
	return u.Username, nil
}

func (id *Identity) reviewer(ctx context.Context, clientIP, token string) (Caller, error) {
	resp, err := id.getAs(ctx, "/auth/reviewer/verify", clientIP, token)
	if err != nil {
		return Caller{}, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return Caller{}, errUnauthenticated
	case resp.StatusCode != http.StatusOK:
		return Caller{}, errUnavailable
	}
	var r staffRecord
	if err := decodeJSON(resp.Body, &r); err != nil || r.ID == "" {
		return Caller{}, errUnavailable
	}
	return r.caller(), nil
}

// staffRecord is a console staff member as auth-service sends them.
type staffRecord struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions,omitempty"`
}

func (r staffRecord) caller() Caller {
	if r.Name == "" {
		r.Name = "Reviewer " + r.ID
	}
	switch r.Role {
	case levelManager, levelAdmin, levelCustom:
	default:
		r.Role = levelSupport
	}
	return Caller{ID: r.ID, Name: r.Name, Kind: KindReviewer, Role: r.Role, Permissions: r.Permissions}
}

// Staff returns the staff member staffID if they can sign in now and answer
// tickets, else errNoSuchStaff. It asks auth-service with the token of someone
// who manages tickets, the only ones it gives the staff list to.
func (id *Identity) Staff(ctx context.Context, clientIP, managerToken, staffID string) (Caller, error) {
	resp, err := id.getAs(ctx, "/admin/staff", clientIP, managerToken)
	if err != nil {
		return Caller{}, err
	}
	defer resp.Body.Close()
	var list struct {
		Staff []staffRecord `json:"staff"`
	}
	if resp.StatusCode != http.StatusOK || decodeJSON(resp.Body, &list) != nil {
		return Caller{}, errUnavailable
	}
	for _, r := range list.Staff {
		if c := r.caller(); staffID != "" && r.ID == staffID && c.can(ticketsReply) {
			return c, nil
		}
	}
	return Caller{}, errNoSuchStaff
}

// getAs calls auth-service on behalf of the reviewer who holds token.
func (id *Identity) getAs(ctx context.Context, path, clientIP, token string) (*http.Response, error) {
	req, err := id.auth.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, errUnavailable
	}
	req.Header.Set("X-Reviewer-Token", token)
	if clientIP != "" {
		req.Header.Set(clientIPHeader, clientIP)
	}
	resp, err := id.auth.Send(req)
	if err != nil {
		return nil, errUnavailable
	}
	return resp, nil
}

// activeCache remembers active users for ttl, bounded to max entries.
type activeCache struct {
	mu  sync.Mutex
	ttl time.Duration
	max int
	m   map[string]activeEntry
}

type activeEntry struct {
	name string
	exp  time.Time
}

func newActiveCache(ttl time.Duration, max int) *activeCache {
	return &activeCache{ttl: ttl, max: max, m: map[string]activeEntry{}}
}

func (c *activeCache) get(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || time.Now().After(e.exp) {
		delete(c.m, id)
		return "", false
	}
	return e.name, true
}

func (c *activeCache) put(id, name string) {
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
	c.m[id] = activeEntry{name: name, exp: time.Now().Add(c.ttl)}
}

// tokenFrom extracts a credential from the places clients send it, in order:
// X-Reviewer-Token, X-Agent-Token, X-Auth-Token, Authorization: Bearer, and
// finally the token query parameter (kept for clients that cannot set
// headers; never logged).
func tokenFrom(r *http.Request) string {
	for _, h := range []string{"X-Reviewer-Token", "X-Agent-Token", "X-Auth-Token"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	if v := r.Header.Get("Authorization"); strings.HasPrefix(v, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
	}
	return r.URL.Query().Get("token")
}

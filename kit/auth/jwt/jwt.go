// Package jwt issues and verifies Ed25519 (EdDSA) access tokens with
// revocation of a single token, a whole session, or every token of a user.
// Revocation markers live in a kv.Store shared by every service (a
// driver's, such as drivers/redis), and each session or user revocation is
// announced on a pubsub.Publisher so long-lived connections can be closed.
//
// Revocation checks fail closed: if the store cannot be reached (after one
// quick retry for a transient blip) the token is rejected.
//
// They also fail closed when the store loses its data. A flush, a failover
// to an empty replica or an eviction deletes the revocation markers, which
// would make revoked tokens valid again. The store therefore carries a
// generation marker (keyGeneration); when it is missing, the store is
// treated as new: every token issued up to that moment is rejected, so users
// sign in again, and the marker is written afresh. See docs/SECURITY.md.
package jwt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/pubsub"
)

var (
	ErrInvalidToken   = errors.New("jwt: invalid token")
	ErrExpiredToken   = errors.New("jwt: token has expired")
	ErrTokenRevoked   = errors.New("jwt: token has been revoked")
	ErrSessionRevoked = errors.New("jwt: session has been revoked")
	// ErrNoStore: revocation needs a kv.Store outside dev.
	ErrNoStore = errors.New("jwt: revocation store not configured")
	// ErrStoreReset is wrapped, together with ErrTokenRevoked, in the error
	// for a token issued before the revocation store lost its data: its
	// revocation status can no longer be known, so the user must sign in
	// again.
	ErrStoreReset = errors.New("jwt: revocation store lost its data")
)

// Access-token lifetime bounds. MaxAccessTTL must stay at or below the TTL of
// the revocation markers, or a revoked token could outlive its marker.
const (
	MinAccessTTL = 5 * time.Minute
	MaxAccessTTL = 24 * time.Hour
	// DefaultAccessTTL is the lifetime of a token when Options.AccessTTL is
	// zero: 15 minutes, the same default as the auth service's ACCESS_TTL. A
	// short lifetime bounds how long a stolen or revoked token stays useful
	// to anything that does not check the revocation store.
	DefaultAccessTTL = 15 * time.Minute
	// RefreshWindow is how long after expiry a token may still be exchanged
	// for a new one; revocation markers are held this much longer. An issuer
	// whose refresh tokens live longer sets Options.SessionTTL.
	RefreshWindow = 7 * 24 * time.Hour
)

// Claims carried by every access token. TenantID, SID and Client are
// optional: single-tenant apps leave TenantID empty, and SID ties a token to
// a revocable login session.
type Claims struct {
	UserID   string   `json:"user_id"`
	Role     string   `json:"role"`
	TenantID string   `json:"tenant_id,omitempty"`
	Email    string   `json:"email"`
	AMR      []string `json:"amr,omitempty"`
	SID      string   `json:"sid,omitempty"`
	Client   string   `json:"client,omitempty"`
	gojwt.RegisteredClaims
}

// Subject describes who a token is issued to.
type Subject struct {
	UserID   string
	Role     string
	TenantID string
	Email    string
	AMR      []string
	SID      string
	Client   string
}

// Options configures a Manager.
type Options struct {
	// Keys signs and verifies (required): NewSigningKeys for the issuer,
	// NewPublicKeys or NewRemoteKeys for services that only verify.
	// KeysFromEnv picks one from the environment.
	Keys Keys
	// Store holds the revocation markers. Required unless Dev is set; every
	// service verifying tokens must share it.
	Store kv.Store
	// AccessTTL defaults to DefaultAccessTTL and must be within
	// [MinAccessTTL, MaxAccessTTL].
	AccessTTL time.Duration
	// SessionTTL is how long a login session can be continued after a token
	// of it was last issued: the lifetime of the issuer's own refresh tokens,
	// plus a margin for a refresh in flight. Session and user revocations are
	// remembered at least this long; set it wherever refresh tokens outlive
	// the default, or a revoked session works again once its marker expires.
	// Zero, or anything shorter than MaxAccessTTL + RefreshWindow (8 days),
	// means that default. Only the manager that revokes needs it.
	SessionTTL time.Duration
	// Issuer, when set, is written to and required in the iss claim.
	Issuer string
	// Dev allows running without a Store (revocation checks are skipped).
	// With a Store, Dev also skips the store-generation check below: a dev
	// store is usually in-process and starts empty on every restart, so
	// every restart would otherwise sign everyone out.
	Dev bool
	// Events receives a JSON notice on EventsChannel on every session or
	// user revocation, so long-lived connections (SSE, WebSockets; see
	// ws.Options.AccountEvents) can be closed. Nil publishes nothing.
	Events pubsub.Publisher
	// EventsChannel defaults to "account:events"; "-" disables publishing.
	EventsChannel string
	Logger        *slog.Logger
}

// Manager issues, verifies and revokes tokens.
type Manager struct {
	keys   Keys
	store  kv.Store
	events pubsub.Publisher
	ttl    time.Duration
	// markerTTL is the lifetime of session and user revocation markers.
	markerTTL time.Duration
	issuer    string
	dev       bool
	channel   string
	log       *slog.Logger
	health    *blipTracker
	now       func() time.Time
	// sleep waits d or until ctx ends; replaced in tests.
	sleep func(ctx context.Context, d time.Duration)
	// reseed serialises starting a new store generation in this process.
	reseed sync.Mutex
}

// New validates o and builds a Manager.
func New(o Options) (*Manager, error) {
	if o.Keys == nil {
		return nil, errors.New("jwt: keys are required")
	}
	if o.Store == nil && !o.Dev {
		return nil, fmt.Errorf("%w (required outside dev)", ErrNoStore)
	}
	ttl := o.AccessTTL
	if ttl == 0 {
		ttl = DefaultAccessTTL
	}
	if ttl < MinAccessTTL || ttl > MaxAccessTTL {
		return nil, fmt.Errorf("jwt: access token TTL %v outside [%v, %v]", ttl, MinAccessTTL, MaxAccessTTL)
	}
	if o.SessionTTL < 0 {
		return nil, fmt.Errorf("jwt: negative session TTL %v", o.SessionTTL)
	}
	ch := o.EventsChannel
	if ch == "" {
		ch = "account:events"
	}
	lg := o.Logger
	if lg == nil {
		lg = slog.Default()
	}
	return &Manager{
		keys: o.Keys, store: o.Store, events: o.Events, ttl: ttl, markerTTL: max(MaxAccessTTL+RefreshWindow, o.SessionTTL), issuer: o.Issuer, dev: o.Dev,
		channel: ch, log: lg, health: newBlipTracker(), now: time.Now, sleep: sleepCtx,
	}, nil
}

// AccessTTL is the lifetime of newly issued tokens.
func (m *Manager) AccessTTL() time.Duration { return m.ttl }

// Issue signs a new access token for s.
//
// With a store it first makes sure the store's generation marker exists, so
// a token is never issued into a store whose revocation history is lost. On
// a brand-new or just-flushed store this waits up to one second (see
// docs/SECURITY.md), and it fails, rather than signing, when the store
// cannot be reached.
func (m *Manager) Issue(s Subject) (string, error) {
	if s.UserID == "" {
		return "", errors.New("jwt: subject user id is required")
	}
	jti, err := NewUUID()
	if err != nil {
		return "", fmt.Errorf("jwt: token id: %w", err)
	}
	var floor int64
	if m.store != nil && !m.dev {
		ctx, cancel := context.WithTimeout(context.Background(), generationTimeout)
		floor, err = m.generation(ctx)
		cancel()
		if err != nil {
			return "", err
		}
	}
	now := m.now()
	if now.Unix() <= floor {
		// Only reachable with a clock behind the node that started the
		// generation. A token must be younger than the floor to survive it.
		now = time.Unix(floor+1, 0)
	}
	c := Claims{
		UserID: s.UserID, Role: s.Role, TenantID: s.TenantID, Email: s.Email,
		AMR: s.AMR, SID: s.SID, Client: s.Client,
		RegisteredClaims: gojwt.RegisteredClaims{
			Issuer:    m.issuer,
			ExpiresAt: gojwt.NewNumericDate(now.Add(m.ttl)),
			IssuedAt:  gojwt.NewNumericDate(now),
			NotBefore: gojwt.NewNumericDate(now),
			ID:        jti,
		},
	}
	kid, method, key, ok := m.keys.signer()
	if !ok {
		return "", ErrCannotSign
	}
	t := gojwt.NewWithClaims(method, c)
	if kid != "" {
		t.Header["kid"] = kid
	}
	return t.SignedString(key)
}

// Verify checks signature, algorithm (pinned to the key set's), key id,
// issuer and revocation.
// An expired but otherwise valid token returns its claims together with
// ErrExpiredToken so a refresh endpoint can act on it; every other failure
// returns nil claims.
func (m *Manager) Verify(ctx context.Context, token string) (*Claims, error) {
	opts := []gojwt.ParserOption{gojwt.WithValidMethods(m.keys.algorithms()), gojwt.WithTimeFunc(m.now)}
	if m.issuer != "" {
		opts = append(opts, gojwt.WithIssuer(m.issuer))
	}
	parsed, err := gojwt.ParseWithClaims(token, &Claims{}, func(t *gojwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return m.keys.verifyKey(ctx, t.Method.Alg(), kid)
	}, opts...)
	expired := false
	if err != nil {
		if errors.Is(err, ErrKeysUnavailable) {
			return nil, err // fail closed, reported as unavailable (503), not as a bad token
		}
		if !errors.Is(err, gojwt.ErrTokenExpired) {
			return nil, ErrInvalidToken
		}
		expired = true
	}
	if parsed == nil {
		return nil, ErrInvalidToken
	}
	claims, ok := parsed.Claims.(*Claims)
	if !ok {
		return nil, ErrInvalidToken
	}
	if err := m.CheckRevocation(ctx, claims); err != nil {
		return nil, err
	}
	if expired {
		return claims, ErrExpiredToken
	}
	if !parsed.Valid {
		return nil, ErrInvalidToken
	}
	return claims, nil
}

// CheckRevocation applies the revocation markers: the store generation (a
// token issued before the store last lost its data is rejected), the token
// id denylist, the session denylist, and the per-user "invalidated before"
// timestamp. It fails closed when the store is unreachable. Claims without
// an issued-at time (a session check on a refresh) skip only the
// generation's age test.
//
// All markers are read in one store request when the store implements
// kv.BatchGetter (the Redis driver does: one MGET), so a check costs one
// round trip however many markers apply; otherwise it reads them one by one.
func (m *Manager) CheckRevocation(ctx context.Context, c *Claims) error {
	if c == nil {
		return ErrInvalidToken
	}
	if m.store == nil {
		if m.dev {
			return nil
		}
		return ErrNoStore
	}
	// keys lists the markers that apply, in the order they are judged.
	var keys []string
	idx := struct{ gen, token, session, user int }{-1, -1, -1, -1}
	add := func(at *int, key string) {
		*at = len(keys)
		keys = append(keys, key)
	}
	if !m.dev {
		add(&idx.gen, keyGeneration)
	}
	if c.ID != "" {
		add(&idx.token, keyDenylist+c.ID)
	}
	if c.SID != "" {
		add(&idx.session, keySession+c.SID)
	}
	if c.UserID != "" {
		add(&idx.user, keyUserBefore+c.UserID)
	}
	if len(keys) == 0 {
		return nil
	}
	vals, err := lookup(ctx, m, "revocation markers", func(ctx context.Context) ([]kv.Value, error) {
		return kv.GetMany(ctx, m.store, keys...)
	})
	if err != nil {
		return err
	}
	if idx.gen >= 0 {
		floor, ok := m.parseGeneration(vals[idx.gen])
		if !ok {
			// No usable marker: the store is new or lost its data. Starting a
			// generation waits out the current second, so it is the one case
			// that costs more than a request.
			if floor, err = m.newGeneration(ctx); err != nil {
				return err
			}
		}
		if c.IssuedAt != nil && c.IssuedAt.Unix() <= floor {
			return fmt.Errorf("%w: %w (issued before %s)", ErrTokenRevoked, ErrStoreReset, time.Unix(floor, 0).UTC().Format(time.RFC3339))
		}
	}
	if idx.token >= 0 && vals[idx.token].Found {
		return ErrTokenRevoked
	}
	if idx.session >= 0 && vals[idx.session].Found {
		return ErrSessionRevoked
	}
	if idx.user >= 0 && vals[idx.user].Found && len(vals[idx.user].Data) > 0 {
		ts, perr := strconv.ParseInt(string(vals[idx.user].Data), 10, 64)
		if perr != nil {
			m.log.Error("jwt: malformed user invalidation marker, failing closed", slog.String("user_id", c.UserID))
			return ErrTokenRevoked
		}
		// iat and the marker both have one-second resolution, so a token
		// from the marker's second cannot be ordered against it: treat it
		// as revoked (fail closed). RevokeAllUserTokens waits out that
		// second before returning, so tokens issued afterwards survive.
		if c.IssuedAt == nil || c.IssuedAt.Unix() <= ts {
			return ErrTokenRevoked
		}
	}
	return nil
}

const (
	keyDenylist   = "jwt:denylist:"
	keySession    = "jwt:sid:"
	keyUserBefore = "jwt:invalidated_before:"
	// keyGeneration holds the unix second up to which every token is
	// rejected. It never expires: its absence means the store lost data.
	keyGeneration = "jwt:store_generation"
	// generationTimeout bounds Issue's store access, including the wait of
	// a new generation.
	generationTimeout = 5 * time.Second
)

// generation returns the generation floor: tokens issued at or before this
// unix second are rejected. A missing or unreadable marker means the store
// was flushed (or is brand new), so a new generation starts.
func (m *Manager) generation(ctx context.Context) (int64, error) {
	floor, ok, err := m.readGeneration(ctx)
	if err != nil || ok {
		return floor, err
	}
	return m.newGeneration(ctx)
}

func (m *Manager) readGeneration(ctx context.Context) (int64, bool, error) {
	vals, err := lookup(ctx, m, "store generation", func(ctx context.Context) ([]kv.Value, error) {
		return kv.GetMany(ctx, m.store, keyGeneration)
	})
	if err != nil {
		return 0, false, err
	}
	floor, ok := m.parseGeneration(vals[0])
	return floor, ok, nil
}

// parseGeneration decodes the generation marker. A missing, empty or
// malformed marker is not usable (ok false): a new generation must start.
func (m *Manager) parseGeneration(v kv.Value) (floor int64, ok bool) {
	if !v.Found || len(v.Data) == 0 {
		return 0, false
	}
	floor, err := strconv.ParseInt(string(v.Data), 10, 64)
	if err != nil || floor < 0 {
		m.log.Error("jwt: malformed store generation marker, starting a new generation")
		return 0, false
	}
	return floor, true
}

// newGeneration records that the store has no history before now. Tokens
// and markers have one-second resolution, so a token issued in the current
// second cannot be told apart from one issued before the data was lost; the
// marker is therefore written only once that second has passed, and while it
// is missing every caller waits here or in Issue, so nothing is accepted or
// signed in between. Concurrent callers, here and in other processes, are
// harmless: whoever finds the marker already written adopts it.
func (m *Manager) newGeneration(ctx context.Context) (int64, error) {
	m.reseed.Lock()
	defer m.reseed.Unlock()
	if floor, ok, err := m.readGeneration(ctx); err != nil || ok {
		return floor, err
	}
	floor := m.now().Unix()
	m.log.Warn("jwt: revocation store has no generation marker (new store or lost data): rejecting every token issued up to now, users must sign in again",
		slog.Time("floor", time.Unix(floor, 0).UTC()))
	if d := time.Unix(floor+1, 0).Sub(m.now()); d > 0 {
		m.sleep(ctx, d)
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("jwt: security check failed (store generation not recorded): %w", err)
	}
	if cur, ok, err := m.readGeneration(ctx); err != nil || ok {
		return cur, err
	}
	if err := m.store.Set(ctx, keyGeneration, []byte(strconv.FormatInt(floor, 10)), 0); err != nil {
		m.log.Error("jwt: recording the store generation failed, rejecting token (fail closed)", slog.String("error", err.Error()))
		return 0, fmt.Errorf("jwt: security check failed (store generation not recorded): %w", err)
	}
	return floor, nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// RevokeToken denylists one token until the end of its refresh window.
// Expired tokens can be revoked (so they cannot be refreshed).
func (m *Manager) RevokeToken(ctx context.Context, token string) error {
	c, err := m.Verify(ctx, token)
	if err != nil && !errors.Is(err, ErrExpiredToken) {
		return err
	}
	if c == nil || c.ID == "" {
		return ErrInvalidToken
	}
	if m.store == nil {
		return ErrNoStore
	}
	if c.ExpiresAt == nil {
		return nil
	}
	ttl := time.Until(c.ExpiresAt.Add(RefreshWindow))
	if ttl <= 0 {
		return nil
	}
	if err := m.store.Set(ctx, keyDenylist+c.ID, []byte("1"), ttl); err != nil {
		return fmt.Errorf("jwt: revoke token: %w", err)
	}
	return nil
}

// RevokeSession denylists every token carrying sid, for as long as the
// session could be continued (Options.SessionTTL).
func (m *Manager) RevokeSession(ctx context.Context, sid string) error {
	if sid == "" {
		return errors.New("jwt: missing sid")
	}
	if m.store == nil {
		return ErrNoStore
	}
	if err := m.store.Set(ctx, keySession+sid, []byte("1"), m.markerTTL); err != nil {
		return fmt.Errorf("jwt: revoke session: %w", err)
	}
	m.publish(ctx, fmt.Sprintf(`{"action":"SESSION_REVOKED","sid":%q}`, sid))
	return nil
}

// RevokeAllUserTokens invalidates every token issued to userID up to and
// including the current second, and returns only after that second has
// passed so a token issued after it returns is never caught. The marker is
// kept as long as RevokeSession's.
func (m *Manager) RevokeAllUserTokens(ctx context.Context, userID string) error {
	if userID == "" {
		return errors.New("jwt: missing user id")
	}
	if m.store == nil {
		return ErrNoStore
	}
	ts := m.now().Unix()
	if err := m.store.Set(ctx, keyUserBefore+userID, []byte(strconv.FormatInt(ts, 10)), m.markerTTL); err != nil {
		return fmt.Errorf("jwt: revoke user tokens: %w", err)
	}
	m.publish(ctx, fmt.Sprintf(`{"action":"ACCOUNT_SUSPENDED","user_id":%q}`, userID))
	if d := time.Until(time.Unix(ts+1, 0)); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
		}
	}
	return nil
}

func (m *Manager) publish(ctx context.Context, payload string) {
	if m.events == nil || m.channel == "-" {
		return
	}
	if err := m.events.Publish(ctx, m.channel, []byte(payload)); err != nil {
		m.log.Warn("jwt: publishing revocation event failed", slog.String("error", err.Error()))
	}
}

// lookup runs one store read with a 2 s bound, retrying once (500 ms) when
// the failure looks like a short blip. Any remaining error fails closed.
func lookup[T any](ctx context.Context, m *Manager, what string, fn func(context.Context) (T, error)) (T, error) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	v, err := fn(cctx)
	cancel()
	if err == nil {
		m.health.success()
		return v, nil
	}
	m.health.failure()
	if m.health.canRetry() {
		rctx, rcancel := context.WithTimeout(ctx, 500*time.Millisecond)
		v, err = fn(rctx)
		rcancel()
		if err == nil {
			m.health.success()
			return v, nil
		}
		m.health.failure()
	}
	m.log.Error("jwt: revocation lookup failed, rejecting token (fail closed)", slog.String("check", what), slog.String("error", err.Error()))
	var zero T
	return zero, fmt.Errorf("jwt: security check failed (%s unreachable): %w", what, err)
}

type blipTracker struct {
	mu          sync.Mutex
	lastSuccess time.Time
	failures    int
}

func newBlipTracker() *blipTracker { return &blipTracker{} }

func (t *blipTracker) success() {
	t.mu.Lock()
	t.lastSuccess, t.failures = time.Now(), 0
	t.mu.Unlock()
}

func (t *blipTracker) failure() {
	t.mu.Lock()
	t.failures++
	t.mu.Unlock()
}

// canRetry allows a retry while failures are few and recent successes exist.
func (t *blipTracker) canRetry() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failures < 3 && (t.lastSuccess.IsZero() || time.Since(t.lastSuccess) <= 5*time.Second)
}

// NewUUID returns an RFC 4122 version 4 UUID.
func NewUUID() (string, error) {
	var u [16]byte
	if _, err := rand.Read(u[:]); err != nil {
		return "", err
	}
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:]), nil
}

// NewSecureToken returns 32 random bytes hex-encoded (refresh tokens, reset
// links, ...).
func NewSecureToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

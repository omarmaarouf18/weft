package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/kv"
)

var errOutage = errors.New("test: store unreachable")

// testStore is the in-memory store with a clock the test moves and
// operations the test makes fail, by key prefix.
type testStore struct {
	kv.Store
	mu     sync.Mutex
	offset time.Duration
	fail   map[string]bool // "<op> <key prefix>", op: get, set or take
	set    []string        // every key set, in order
}

func newTestStore() *testStore {
	s := &testStore{fail: map[string]bool{}}
	s.Store = kv.NewMemory(kv.MemoryOptions{Now: func() time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return time.Now().Add(s.offset)
	}})
	return s
}

func (s *testStore) advance(d time.Duration) {
	s.mu.Lock()
	s.offset += d
	s.mu.Unlock()
}

// setDown makes op on keys starting with prefix fail, or work again.
func (s *testStore) setDown(op, prefix string, down bool) {
	s.mu.Lock()
	s.fail[op+" "+prefix] = down
	s.mu.Unlock()
}

func (s *testStore) check(op, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for f, down := range s.fail {
		if o, prefix, _ := strings.Cut(f, " "); down && o == op && strings.HasPrefix(key, prefix) {
			return errOutage
		}
	}
	return nil
}

func (s *testStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := s.check("get", key); err != nil {
		return nil, false, err
	}
	return s.Store.Get(ctx, key)
}

func (s *testStore) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	if err := s.check("set", key); err != nil {
		return err
	}
	s.mu.Lock()
	s.set = append(s.set, key)
	s.mu.Unlock()
	return s.Store.Set(ctx, key, v, ttl)
}

func (s *testStore) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if err := s.check("take", key); err != nil {
		return nil, false, err
	}
	return s.Store.Take(ctx, key)
}

// flakyUsers is a user store that can be made unreachable.
type flakyUsers struct {
	UserStore
	mu   sync.Mutex
	down bool
}

func (f *flakyUsers) setDown(d bool) {
	f.mu.Lock()
	f.down = d
	f.mu.Unlock()
}

func (f *flakyUsers) Get(ctx context.Context, id string) (*User, error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return nil, errOutage
	}
	return f.UserStore.Get(ctx, id)
}

func newStoreHarness(t *testing.T) (*harness, *testStore) {
	t.Helper()
	st := newTestStore()
	return newHarnessStore(t, map[string]string{"APP_ENV": "test"}, st), st
}

func (h *harness) refresh(token string) (int, map[string]any) {
	h.t.Helper()
	return h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": token})
}

// TestRevokedSessionStaysRevoked: a revoked session cannot be refreshed for
// as long as any refresh token of it is stored, not only at first.
func TestRevokedSessionStaysRevoked(t *testing.T) {
	const almost = 30*24*time.Hour - time.Hour // just before the default REFRESH_TTL ends
	for _, after := range []time.Duration{0, 9 * 24 * time.Hour, almost} {
		t.Run("logout without the refresh token, "+after.String(), func(t *testing.T) {
			h, st := newStoreHarness(t)
			access, refresh, _ := h.login("email", "alice@example.com")
			if code, _ := h.do("POST", "/auth/logout", access, nil); code != 204 {
				t.Fatalf("logout: %d", code)
			}
			st.advance(after)
			if code, _ := h.refresh(refresh); code != 401 {
				t.Fatalf("refresh of a signed-out session: %d, want 401", code)
			}
		})
		t.Run("refresh token reuse, "+after.String(), func(t *testing.T) {
			h, st := newStoreHarness(t)
			_, first, _ := h.login("email", "alice@example.com")
			code, out := h.refresh(first)
			if code != 200 {
				t.Fatalf("refresh: %d", code)
			}
			if code, _ := h.refresh(first); code != 401 {
				t.Fatalf("reused refresh token: %d, want 401", code)
			}
			st.advance(after)
			if code, _ := h.refresh(out["refresh_token"].(string)); code != 401 {
				t.Fatalf("refresh of the revoked session: %d, want 401", code)
			}
		})
	}
}

// TestRefreshSurvivesAnOutage: whatever a refresh needs may be unreachable
// for a moment. The client is told to try again (503), and the same refresh
// token then works: it was not spent, and the retry is not taken for theft.
func TestRefreshSurvivesAnOutage(t *testing.T) {
	stores := map[string][2]string{
		"reading the refresh token":  {"get", "auth:refresh:"},
		"the session's revocation":   {"get", "jwt:sid:"},
		"the user's revocation":      {"get", "auth:revoked:"},
		"storing the new token":      {"set", "auth:refresh:"},
		"marking the old token used": {"set", "auth:refresh-used:"},
		"consuming the old token":    {"take", "auth:refresh:"},
	}
	check := func(t *testing.T, h *harness, setDown func(bool)) {
		t.Helper()
		_, refresh, uid := h.login("email", "alice@example.com")
		if strings.HasPrefix(t.Name(), "TestRefreshSurvivesAnOutage/marking") {
			refresh = unsignedToken(h, uid, "old-session") // others leave no mark
		}
		setDown(true)
		for i := range 2 {
			if code, out := h.refresh(refresh); code != 503 || out["code"] != httpx.ErrCodeUnavailable {
				t.Fatalf("refresh %d during the outage: %d %v, want 503", i, code, out)
			}
		}
		setDown(false)
		code, out := h.refresh(refresh)
		if code != 200 {
			t.Fatalf("refresh after the outage: %d, want 200", code)
		}
		if code, _ := h.do("GET", "/auth/me", out["access_token"].(string), nil); code != 200 {
			t.Fatalf("access token after the outage: %d, want 200", code)
		}
	}
	t.Run("reading the user", func(t *testing.T) {
		h := newHarness(t)
		users := &flakyUsers{UserStore: h.a.users}
		h.a.users = users
		check(t, h, users.setDown)
	})
	for name, f := range stores {
		t.Run(name, func(t *testing.T) {
			h, st := newStoreHarness(t)
			check(t, h, func(down bool) { st.setDown(f[0], f[1], down) })
		})
	}
}

// TestRefreshOfAMissingUserIsRefused: only a user who is really gone gets the
// final answer.
func TestRefreshOfAMissingUserIsRefused(t *testing.T) {
	h := newHarness(t)
	_, refresh, _ := h.login("email", "alice@example.com")
	h.a.users = NewMemoryUsers()
	if code, _ := h.refresh(refresh); code != 401 {
		t.Fatalf("refresh for a user that does not exist: %d, want 401", code)
	}
}

// TestParallelRefreshesGiveOneSession: two requests with one refresh token
// never both get tokens that go on working.
func TestParallelRefreshesGiveOneSession(t *testing.T) {
	h := newHarness(t)
	_, refresh, _ := h.login("email", "alice@example.com")
	type answer struct {
		code int
		out  map[string]any
	}
	const n = 8
	answers := make(chan answer, n)
	for range n {
		go func() {
			code, out := h.refresh(refresh)
			answers <- answer{code, out}
		}()
	}
	ok := 0
	for range n {
		switch a := <-answers; a.code {
		case 200:
			ok++
		case 401:
		default:
			t.Errorf("parallel refresh: %d", a.code)
		}
	}
	if ok != 1 {
		t.Fatalf("%d of %d parallel refreshes succeeded, want 1", ok, n)
	}
}

// TestReuseIsNotAnsweredBeforeTheSessionIsRevoked: when the session of a
// reused token cannot be revoked, the caller is told to retry and the next
// use revokes it.
func TestReuseIsNotAnsweredBeforeTheSessionIsRevoked(t *testing.T) {
	h, st := newStoreHarness(t)
	var audit lockedBuffer
	h.a.svc.Audit = httpx.NewAuditor("auth", httpx.WithAuditOutput(&audit))
	_, first, _ := h.login("email", "alice@example.com")
	_, out := h.refresh(first)

	lastReuse := func() string {
		evs := audit.events(t)
		if len(evs) == 0 || evs[len(evs)-1].EventType != "refresh_token_reuse" {
			t.Fatalf("last security event = %+v, want refresh_token_reuse", evs)
		}
		return evs[len(evs)-1].Detail
	}
	st.setDown("get", "jwt:sid:", true)
	if code, _ := h.refresh(first); code != 503 {
		t.Fatalf("reuse while the session's state is unknown: %d, want 503", code)
	}
	st.setDown("get", "jwt:sid:", false)
	st.setDown("set", "jwt:sid:", true)
	if code, _ := h.refresh(first); code != 503 {
		t.Fatalf("reuse while the session cannot be revoked: %d, want 503", code)
	}
	if d := lastReuse(); d != "session not revoked" {
		t.Errorf("audit detail = %q, want session not revoked", d)
	}
	st.setDown("set", "jwt:sid:", false)
	if code, _ := h.refresh(first); code != 401 {
		t.Fatalf("reuse after the outage: %d, want 401", code)
	}
	if d := lastReuse(); d != "session revoked" {
		t.Errorf("audit detail = %q, want session revoked", d)
	}
	if code, _ := h.do("GET", "/auth/me", out["access_token"].(string), nil); code != 401 {
		t.Fatalf("access token of the revoked session: %d, want 401", code)
	}
}

// TestRoleChangeReportsAFailedSignOut: while tokens with the old role cannot
// be revoked, the caller must not read the change as done.
func TestRoleChangeReportsAFailedSignOut(t *testing.T) {
	h, st := newStoreHarness(t)
	var audit lockedBuffer
	h.a.svc.Audit = httpx.NewAuditor("auth", httpx.WithAuditOutput(&audit))
	access, _, uid := h.login("email", "alice@example.com")
	setRole := func() int {
		code, _ := h.do("POST", "/internal/users/"+uid+"/role", "", map[string]string{"role": "viewer"})
		return code
	}
	st.setDown("set", "jwt:invalidated_before:", true)
	if code := setRole(); code != 503 {
		t.Fatalf("role change while tokens cannot be revoked: %d, want 503", code)
	}
	// The stored role did change, so the audit trail says so.
	if evs := audit.events(t); evs[len(evs)-1].EventType != "role_changed" {
		t.Errorf("last security event = %+v, want role_changed", evs[len(evs)-1])
	}
	st.setDown("set", "jwt:invalidated_before:", false)
	if code := setRole(); code != 204 {
		t.Fatalf("retried role change: %d, want 204", code)
	}
	if code, _ := h.do("GET", "/auth/me", access, nil); code != 401 {
		t.Fatalf("token with the old role: %d, want 401", code)
	}
}

// TestRefreshEndsWithTheStoreGeneration: deleting the generation marker signs
// everyone out (docs/OPERATIONS.md, "Checking the revocation store"), also a
// client whose refresh record survived, and it is not reported as theft.
// Signing in again works, and so does refreshing the new session.
func TestRefreshEndsWithTheStoreGeneration(t *testing.T) {
	ctx := context.Background()
	h, st := newStoreHarness(t)
	var audit lockedBuffer
	h.a.svc.Audit = httpx.NewAuditor("auth", httpx.WithAuditOutput(&audit))
	// The harness runs in dev mode, where the generation is not checked.
	keys, _ := jwt.SigningKeysFromEnv(config.FromMap(map[string]string{"APP_ENV": "test"}), jwt.EnvOptions{})
	m, err := jwt.New(jwt.Options{Keys: keys, Store: st, SessionTTL: h.a.cfg.RefreshTTL + refreshMargin})
	if err != nil {
		t.Fatal(err)
	}
	h.a.jwt = m

	access, refresh, _ := h.login("email", "alice@example.com")
	if _, err := m.Verify(ctx, access); err != nil {
		t.Fatalf("access token before: %v", err)
	}
	if err := st.Delete(ctx, "jwt:store_generation"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code, _ := h.refresh(refresh); code != 401 {
			t.Fatalf("refresh with a token from before the reset: %d, want 401", code)
		}
	}
	if _, err := m.Verify(ctx, access); !errors.Is(err, jwt.ErrStoreReset) {
		t.Fatalf("access token after the reset: %v, want ErrStoreReset", err)
	}
	for _, e := range audit.events(t) {
		if e.EventType == "refresh_token_reuse" {
			t.Fatalf("reported as reuse: %+v", e)
		}
	}

	_, refresh, _ = h.login("email", "alice@example.com")
	if code, _ := h.refresh(refresh); code != 200 {
		t.Fatalf("refresh of a new session: %d, want 200", code)
	}
}

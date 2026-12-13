package jwt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

// fakeClock is a manually advanced clock. Sleeping advances it, so the
// one-second wait for a new store generation costs no real time.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_900_000_000, 300_000_000)} // 0.3 s into a second
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) sleep(_ context.Context, d time.Duration) { c.Advance(d) }

// flushableStore is a kv.Store whose whole content can be wiped (FLUSHALL),
// and whose reads can be switched off.
type flushableStore struct {
	mu    sync.Mutex
	clock *fakeClock
	inner kv.Store
	down  bool
}

func newFlushableStore(c *fakeClock) *flushableStore {
	return &flushableStore{clock: c, inner: kv.NewMemory(kv.MemoryOptions{Now: c.Now})}
}

func (s *flushableStore) Flush() {
	s.mu.Lock()
	s.inner = kv.NewMemory(kv.MemoryOptions{Now: s.clock.Now})
	s.mu.Unlock()
}

func (s *flushableStore) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *flushableStore) get() (kv.Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, errors.New("connection refused")
	}
	return s.inner, nil
}

func (s *flushableStore) Get(ctx context.Context, k string) ([]byte, bool, error) {
	in, err := s.get()
	if err != nil {
		return nil, false, err
	}
	return in.Get(ctx, k)
}

func (s *flushableStore) GetMany(ctx context.Context, keys []string) ([]kv.Value, error) {
	in, err := s.get()
	if err != nil {
		return nil, err
	}
	return kv.GetMany(ctx, in, keys...)
}

func (s *flushableStore) Set(ctx context.Context, k string, v []byte, ttl time.Duration) error {
	in, err := s.get()
	if err != nil {
		return err
	}
	return in.Set(ctx, k, v, ttl)
}

func (s *flushableStore) Delete(ctx context.Context, k string) error {
	in, err := s.get()
	if err != nil {
		return err
	}
	return in.Delete(ctx, k)
}

func (s *flushableStore) Take(ctx context.Context, k string) ([]byte, bool, error) {
	in, err := s.get()
	if err != nil {
		return nil, false, err
	}
	return in.Take(ctx, k)
}

func (s *flushableStore) Replace(ctx context.Context, k string, v []byte) (bool, error) {
	in, err := s.get()
	if err != nil {
		return false, err
	}
	return in.Replace(ctx, k, v)
}

// newGenManager builds a production-mode Manager (no Dev) on st with the
// fake clock. Several managers over one store model several services.
func newGenManager(t *testing.T, c *fakeClock, st kv.Store, keys Keys) *Manager {
	t.Helper()
	m, err := New(Options{Keys: keys, Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	m.now, m.sleep = c.Now, c.sleep
	return m
}

func TestFreshStoreAcceptsTokensIssuedRightAway(t *testing.T) {
	c := newFakeClock()
	m := newGenManager(t, c, newFlushableStore(c), testKeys(t))
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	// Same second as the first Issue: the new generation must not catch it.
	if _, err := m.Verify(context.Background(), tok); err != nil {
		t.Fatalf("token issued on a brand-new store: %v", err)
	}
}

// The scenario of issue #46: revoke, lose the store, verify again.
func TestFlushedStoreDoesNotResurrectRevokedTokens(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))

	revoked, err := m.Issue(Subject{UserID: "u1", SID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := m.Issue(Subject{UserID: "u2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RevokeToken(ctx, revoked); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, revoked); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("before the flush: %v, want ErrTokenRevoked", err)
	}

	st.Flush() // the markers are gone

	_, err = m.Verify(ctx, revoked)
	if !errors.Is(err, ErrTokenRevoked) || !errors.Is(err, ErrStoreReset) {
		t.Fatalf("revoked token after the flush: %v, want ErrTokenRevoked and ErrStoreReset", err)
	}
	// Tokens that were not revoked cannot be told apart from revoked ones,
	// so they go too: everyone signs in again.
	if _, err := m.Verify(ctx, kept); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("other token after the flush: %v, want ErrStoreReset", err)
	}

	// A new sign-in works, in this second and the next, and can be revoked.
	fresh, err := m.Issue(Subject{UserID: "u1", SID: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, fresh); err != nil {
		t.Fatalf("token issued after the flush: %v", err)
	}
	c.Advance(10 * time.Second)
	if _, err := m.Verify(ctx, fresh); err != nil {
		t.Fatalf("later: %v", err)
	}
	if _, err := m.Verify(ctx, revoked); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("revoked token later: %v, want it to stay rejected", err)
	}
	if err := m.RevokeToken(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, fresh); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("revoking after the flush: %v", err)
	}
}

// A token issued in the very second the loss is noticed cannot be ordered
// against it, so it is rejected (the same rule as RevokeAllUserTokens).
func TestTokenFromTheSecondOfTheFlushIsRejected(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	st.Flush()
	c.Advance(400 * time.Millisecond) // still the same second
	if _, err := m.Verify(ctx, tok); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("same-second token: %v, want ErrStoreReset", err)
	}
}

// Issuer and verifier are separate processes on one store. Whichever
// notices the loss first starts the new generation; the other adopts it.
func TestServicesAgreeOnTheNewGeneration(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	keys := testKeys(t)
	issuer := newGenManager(t, c, st, keys)
	pub, err := NewPublicKeys(testKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	verifier := newGenManager(t, c, st, pub)

	old, err := issuer.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(ctx, old); err != nil {
		t.Fatal(err)
	}

	st.Flush()
	c.Advance(5 * time.Second)

	// The verifier is first: it rejects the old token and starts the generation.
	if _, err := verifier.Verify(ctx, old); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("verifier after the flush: %v", err)
	}
	floor, _, _ := st.Get(ctx, keyGeneration)
	// The issuer adopts it (no second wait, no new floor) and its tokens verify.
	fresh, err := issuer.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(ctx, fresh); err != nil {
		t.Fatalf("token issued after the generation started: %v", err)
	}
	if again, _, _ := st.Get(ctx, keyGeneration); string(again) != string(floor) {
		t.Fatalf("generation changed from %s to %s", floor, again)
	}
	if _, err := issuer.Verify(ctx, old); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("issuer, old token: %v", err)
	}
}

func TestStoreOutageFailsClosedWithoutStartingAGeneration(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	st.SetDown(true)
	_, err = m.Verify(ctx, tok)
	if err == nil || errors.Is(err, ErrTokenRevoked) || errors.Is(err, ErrStoreReset) {
		t.Fatalf("Verify with the store down: %v, want an unavailable error", err)
	}
	if _, err := m.Issue(Subject{UserID: "u1"}); err == nil {
		t.Fatal("Issue must not sign while the store is unreachable")
	}
	st.SetDown(false)
	if _, err := m.Verify(ctx, tok); err != nil {
		t.Fatalf("after the outage the existing generation still holds: %v", err)
	}
}

func TestMalformedGenerationMarkerStartsANewGeneration(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, keyGeneration, []byte("not-a-number"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, tok); !errors.Is(err, ErrStoreReset) {
		t.Fatalf("malformed marker: %v, want ErrStoreReset", err)
	}
	v, ok, _ := st.Get(ctx, keyGeneration)
	if _, err := strconv.ParseInt(string(v), 10, 64); !ok || err != nil {
		t.Fatalf("marker was not rewritten: %q", v)
	}
}

func TestSessionCheckWithoutIssuedAtOnlyEnsuresTheGeneration(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))
	// The auth service's refresh path checks the session with bare claims.
	if err := m.CheckRevocation(ctx, &Claims{SID: "s1"}); err != nil {
		t.Fatalf("bare session claims on a new store: %v", err)
	}
	if err := m.RevokeSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := m.CheckRevocation(ctx, &Claims{SID: "s1"}); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("revoked session: %v", err)
	}
}

func TestDevManagerDoesNotUseTheGeneration(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m, err := New(Options{Keys: testKeys(t), Store: st, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Get(ctx, keyGeneration); ok {
		t.Fatal("a dev manager must not write a generation marker")
	}
}

func TestConcurrentVerifiesAfterAFlush(t *testing.T) {
	ctx := context.Background()
	c := newFakeClock()
	st := newFlushableStore(c)
	m := newGenManager(t, c, st, testKeys(t))
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	st.Flush()

	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Verify(ctx, tok)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, ErrStoreReset) {
			t.Fatalf("concurrent verify: %v, want ErrStoreReset", err)
		}
	}
}

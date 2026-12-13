package jwt

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

// countingStore counts the requests that reach the store. It hides the
// store's optional interfaces unless batch is set.
type countingStore struct {
	inner    kv.Store
	batch    bool
	requests atomic.Int64
	down     atomic.Bool
}

func (c *countingStore) fail() error {
	c.requests.Add(1)
	if c.down.Load() {
		return errors.New("connection refused")
	}
	return nil
}

func (c *countingStore) Get(ctx context.Context, k string) ([]byte, bool, error) {
	if err := c.fail(); err != nil {
		return nil, false, err
	}
	return c.inner.Get(ctx, k)
}

func (c *countingStore) Set(ctx context.Context, k string, v []byte, ttl time.Duration) error {
	return c.inner.Set(ctx, k, v, ttl)
}
func (c *countingStore) Delete(ctx context.Context, k string) error { return c.inner.Delete(ctx, k) }
func (c *countingStore) Take(ctx context.Context, k string) ([]byte, bool, error) {
	return c.inner.Take(ctx, k)
}
func (c *countingStore) Replace(ctx context.Context, k string, v []byte) (bool, error) {
	return c.inner.Replace(ctx, k, v)
}

// batchStore adds the optional kv.BatchGetter.
type batchStore struct{ *countingStore }

func (b batchStore) GetMany(ctx context.Context, keys []string) ([]kv.Value, error) {
	if err := b.fail(); err != nil {
		return nil, err
	}
	return kv.GetMany(ctx, b.inner, keys...)
}

func newCountingManager(t *testing.T, batch bool) (*Manager, *countingStore) {
	t.Helper()
	cs := &countingStore{inner: kv.NewMemory(kv.MemoryOptions{}), batch: batch}
	var st kv.Store = cs
	if batch {
		st = batchStore{cs}
	}
	m, err := New(Options{Keys: testKeys(t), Store: st, Issuer: "core"})
	if err != nil {
		t.Fatal(err)
	}
	return m, cs
}

// TestVerifyReadsAllRevocationMarkersInOneRequest: a token with an id, a
// session and a user is judged on four markers plus the store generation;
// on a store that can batch reads that is one request, not five.
func TestVerifyReadsAllRevocationMarkersInOneRequest(t *testing.T) {
	m, cs := newCountingManager(t, true)
	ctx := context.Background()
	tok, err := m.Issue(Subject{UserID: "u1", SID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	cs.requests.Store(0)
	if _, err := m.Verify(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if got := cs.requests.Load(); got != 1 {
		t.Fatalf("Verify made %d store requests, want 1", got)
	}
}

// TestRevocationWithoutBatchReadsStillWorks: a store without BatchGetter
// (a third-party driver) is read marker by marker, with the same verdicts.
func TestRevocationWithoutBatchReadsStillWorks(t *testing.T) {
	for _, batch := range []bool{true, false} {
		name := "single reads"
		if batch {
			name = "batched read"
		}
		t.Run(name, func(t *testing.T) {
			m, cs := newCountingManager(t, batch)
			ctx := context.Background()
			issue := func(u, sid string) string {
				tok, err := m.Issue(Subject{UserID: u, SID: sid})
				if err != nil {
					t.Fatal(err)
				}
				return tok
			}
			tokRevoked, sidRevoked, userRevoked, ok := issue("u1", "s1"), issue("u2", "sid-revoked"), issue("u3", "s3"), issue("u4", "s4")
			if err := m.RevokeToken(ctx, tokRevoked); err != nil {
				t.Fatal(err)
			}
			if err := m.RevokeSession(ctx, "sid-revoked"); err != nil {
				t.Fatal(err)
			}
			if err := m.RevokeAllUserTokens(ctx, "u3"); err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				tok  string
				want error
			}{{tokRevoked, ErrTokenRevoked}, {sidRevoked, ErrSessionRevoked}, {userRevoked, ErrTokenRevoked}, {ok, nil}} {
				if _, err := m.Verify(ctx, c.tok); !errors.Is(err, c.want) {
					t.Errorf("Verify = %v, want %v", err, c.want)
				}
			}
			cs.down.Store(true)
			if _, err := m.Verify(ctx, ok); err == nil || errors.Is(err, ErrTokenRevoked) {
				t.Fatalf("store down: Verify = %v, want a fail-closed security check error", err)
			}
		})
	}
}

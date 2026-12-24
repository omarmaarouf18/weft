package jwt

import (
	"context"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

// ttlStore records the lifetime of each entry.
type ttlStore struct {
	kv.Store
	ttl map[string]time.Duration
}

func (s *ttlStore) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	s.ttl[key] = ttl
	return s.Store.Set(ctx, key, v, ttl)
}

// TestRevocationMarkersCoverTheSession: session and user markers live as long
// as Options.SessionTTL asks, and never shorter than an access token with its
// refresh window.
func TestRevocationMarkersCoverTheSession(t *testing.T) {
	const floor = MaxAccessTTL + RefreshWindow
	for _, tc := range []struct{ session, want time.Duration }{
		{0, floor},
		{time.Hour, floor},
		{30 * 24 * time.Hour, 30 * 24 * time.Hour},
	} {
		st := &ttlStore{Store: kv.NewMemory(kv.MemoryOptions{}), ttl: map[string]time.Duration{}}
		m, err := New(Options{Keys: testKeys(t), Store: st, SessionTTL: tc.session})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.RevokeSession(context.Background(), "s1"); err != nil {
			t.Fatal(err)
		}
		if err := m.RevokeAllUserTokens(context.Background(), "u1"); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{keySession + "s1", keyUserBefore + "u1"} {
			if got := st.ttl[key]; got != tc.want {
				t.Errorf("SessionTTL %v: %s lives %v, want %v", tc.session, key, got, tc.want)
			}
		}
	}
	if _, err := New(Options{Keys: testKeys(t), Dev: true, SessionTTL: -time.Second}); err == nil {
		t.Error("a negative SessionTTL must be refused")
	}
}

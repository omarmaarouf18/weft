package jwt

import (
	"context"
	"errors"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/omarmaarouf18/weft/kit/internal/eventfixtures"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/pubsub"
)

const secret = "0123456789abcdef0123456789abcdef-test"

// downStore is a kv.Store that can be switched off to simulate an outage.
type downStore struct {
	kv.Store
	down bool
}

func (d *downStore) Get(ctx context.Context, k string) ([]byte, bool, error) {
	if d.down {
		return nil, false, errors.New("connection refused")
	}
	return d.Store.Get(ctx, k)
}

// GetMany makes downStore a kv.BatchGetter, as the Redis driver's store is,
// so the revocation tests below run on the one-request path.
func (d *downStore) GetMany(ctx context.Context, keys []string) ([]kv.Value, error) {
	if d.down {
		return nil, errors.New("connection refused")
	}
	return kv.GetMany(ctx, d.Store, keys...)
}

func newManager(t *testing.T) (*Manager, *downStore) {
	t.Helper()
	st := &downStore{Store: kv.NewMemory(kv.MemoryOptions{})}
	m, err := New(Options{Keys: testKeys(t), Store: st, Issuer: "core"})
	if err != nil {
		t.Fatal(err)
	}
	return m, st
}

func TestIssueVerifyRoundTrip(t *testing.T) {
	m, _ := newManager(t)
	tok, err := m.Issue(Subject{UserID: "u1", Role: "admin", TenantID: "t1", Email: "a@b.c", SID: "s1", AMR: []string{"otp"}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.Verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.UserID != "u1" || c.Role != "admin" || c.TenantID != "t1" || c.SID != "s1" || c.ID == "" || len(c.AMR) != 1 {
		t.Fatalf("claims = %+v", c)
	}
}

func TestRejectsForeignAlgorithmsAndIssuers(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	none := gojwt.NewWithClaims(gojwt.SigningMethodNone, Claims{UserID: "u1"})
	s, _ := none.SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if _, err := m.Verify(ctx, s); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("alg=none: %v", err)
	}
	hs512 := gojwt.NewWithClaims(gojwt.SigningMethodHS512, Claims{UserID: "u1", RegisteredClaims: gojwt.RegisteredClaims{Issuer: "core"}})
	s, _ = hs512.SignedString([]byte(secret))
	if _, err := m.Verify(ctx, s); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("HS512: %v", err)
	}
	// Correct key and algorithm, wrong issuer.
	other := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, Claims{UserID: "u1", RegisteredClaims: gojwt.RegisteredClaims{Issuer: "someone-else"}})
	other.Header["kid"] = testKey.ID
	s, _ = other.SignedString(testKey.Private)
	if _, err := m.Verify(ctx, s); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("foreign issuer: %v", err)
	}
	if _, err := m.Verify(ctx, "garbage"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestExpiredReturnsClaimsForRefresh(t *testing.T) {
	m, _ := newManager(t)
	m.now = func() time.Time { return time.Now().Add(-25 * time.Hour) }
	tok, _ := m.Issue(Subject{UserID: "u1"})
	m.now = time.Now
	c, err := m.Verify(context.Background(), tok)
	if !errors.Is(err, ErrExpiredToken) || c == nil || c.UserID != "u1" {
		t.Fatalf("expired: claims=%v err=%v", c, err)
	}
}

func TestRevocation(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()

	tok, _ := m.Issue(Subject{UserID: "u1", SID: "s1"})
	if err := m.RevokeToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, tok); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("revoked token: %v", err)
	}

	tok2, _ := m.Issue(Subject{UserID: "u2", SID: "s2"})
	if err := m.RevokeSession(ctx, "s2"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, tok2); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("revoked session: %v", err)
	}

	tok3, _ := m.Issue(Subject{UserID: "u3"})
	if err := m.RevokeAllUserTokens(ctx, "u3"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, tok3); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("user-wide revocation: %v", err)
	}
	fresh, _ := m.Issue(Subject{UserID: "u3"})
	if _, err := m.Verify(ctx, fresh); err != nil {
		t.Fatalf("token issued after RevokeAllUserTokens returned must be valid: %v", err)
	}
}

func TestFailsClosedWhenStoreIsDown(t *testing.T) {
	m, st := newManager(t)
	tok, _ := m.Issue(Subject{UserID: "u1"})
	st.down = true
	if _, err := m.Verify(context.Background(), tok); err == nil {
		t.Fatal("verification must fail when the revocation store is unreachable")
	}
}

func TestConstructionRules(t *testing.T) {
	k, err := GenerateSigningKey("test")
	if err != nil {
		t.Fatal(err)
	}
	sk, err := NewSigningKeys(k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Keys: sk}); !errors.Is(err, ErrNoStore) {
		t.Fatalf("no store outside dev: %v", err)
	}
	if _, err := New(Options{Keys: sk, Dev: true}); err != nil {
		t.Fatalf("dev without a store: %v", err)
	}
	if _, err := New(Options{Keys: sk, Dev: true, AccessTTL: time.Minute}); err == nil {
		t.Fatal("TTL below minimum must be refused")
	}
	if _, err := New(Options{Dev: true}); err == nil {
		t.Fatal("missing keys must be refused")
	}
}

func TestRevocationsAreAnnounced(t *testing.T) {
	ps := pubsub.NewMemory(pubsub.MemoryOptions{})
	got := make(chan string, 4)
	sub, err := ps.Subscribe(context.Background(), func(_ string, msg []byte) { got <- string(msg) }, "account:events")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	m, err := New(Options{Keys: testKeys(t), Store: kv.NewMemory(kv.MemoryOptions{}), Events: ps})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The payloads are the contract in docs/events.md: byte-for-byte the
	// fixtures the consumer (ws) is tested with.
	if err := m.RevokeSession(ctx, "sid-alice"); err != nil {
		t.Fatal(err)
	}
	if err := m.RevokeAllUserTokens(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{string(eventfixtures.SessionRevoked()), string(eventfixtures.AccountSuspended())} {
		select {
		case msg := <-got:
			if msg != want {
				t.Fatalf("event = %s, want %s", msg, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("event %s not published", want)
		}
	}
}

// TestDefaultAccessTTLIsFifteenMinutes: an issuer built without an explicit
// lifetime issues 15-minute tokens, not day-long ones.
func TestDefaultAccessTTLIsFifteenMinutes(t *testing.T) {
	m, _ := newManager(t)
	if m.AccessTTL() != 15*time.Minute || DefaultAccessTTL != 15*time.Minute {
		t.Fatalf("AccessTTL = %v, DefaultAccessTTL = %v, want 15m", m.AccessTTL(), DefaultAccessTTL)
	}
	tok, err := m.Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.Verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ExpiresAt.Sub(c.IssuedAt.Time); got != 15*time.Minute {
		t.Fatalf("token lifetime = %v, want 15m", got)
	}
}

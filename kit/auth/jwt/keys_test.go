package jwt

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/omarmaarouf18/weft/kit/config"
)

// testKey is a fixed, obviously fake key (seed 0x00..0x1f).
var testKey = func() SigningKey {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	return SigningKey{ID: "test-1", Private: ed25519.NewKeyFromSeed(seed)}
}()

func testKeys(t *testing.T) *SigningKeys {
	t.Helper()
	k, err := NewSigningKeys(testKey)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func manager(t *testing.T, keys Keys) *Manager {
	t.Helper()
	m, err := New(Options{Keys: keys, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEd25519IssueAndVerifyWithKeyID(t *testing.T) {
	issuer := manager(t, testKeys(t))
	tok, err := issuer.Issue(Subject{UserID: "u1", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, _ := gojwt.NewParser().ParseUnverified(tok, &Claims{})
	if parsed.Header["alg"] != "EdDSA" || parsed.Header["kid"] != "test-1" {
		t.Fatalf("header = %v", parsed.Header)
	}
	pub, _ := NewPublicKeys(testKey.Public())
	verifier := manager(t, pub)
	c, err := verifier.Verify(context.Background(), tok)
	if err != nil || c.UserID != "u1" || c.Role != "admin" {
		t.Fatalf("Verify = %+v, %v", c, err)
	}
	if _, err := verifier.Issue(Subject{UserID: "u1"}); !errors.Is(err, ErrCannotSign) {
		t.Fatalf("a verifier must not sign: %v", err)
	}
}

func TestRotation(t *testing.T) {
	old := testKey
	next, _ := GenerateSigningKey("test-2")
	oldTok, _ := manager(t, testKeys(t)).Issue(Subject{UserID: "u1"})

	// Step 1: the issuer signs with the new key and still verifies the old one.
	both, _ := NewSigningKeys(next, old)
	m := manager(t, both)
	newTok, _ := m.Issue(Subject{UserID: "u1"})
	for name, tok := range map[string]string{"old": oldTok, "new": newTok} {
		if _, err := m.Verify(context.Background(), tok); err != nil {
			t.Fatalf("%s token during rotation: %v", name, err)
		}
	}
	// Step 2: the old key is dropped; its tokens stop verifying.
	only, _ := NewSigningKeys(next)
	if _, err := manager(t, only).Verify(context.Background(), oldTok); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("token of a dropped key: %v", err)
	}
}

func TestAlgorithmConfusionIsRefused(t *testing.T) {
	ctx := context.Background()
	pub, _ := NewPublicKeys(testKey.Public())
	verifier := manager(t, pub)
	// HS256 "signed" with the public key bytes: the classic confusion attack.
	hs := gojwt.NewWithClaims(gojwt.SigningMethodHS256, Claims{UserID: "attacker"})
	hs.Header["kid"] = "test-1"
	forged, _ := hs.SignedString([]byte(testKey.Public().Key))
	if _, err := verifier.Verify(ctx, forged); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("HS256 with the public key: %v", err)
	}
	// EdDSA without a kid.
	nokid := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, Claims{UserID: "u1"})
	s, _ := nokid.SignedString(testKey.Private)
	if _, err := verifier.Verify(ctx, s); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("token without kid: %v", err)
	}
}

// TestHS256TokensAreRejectedByEveryVerifier: HS256 support was removed in v1
// (ADR 0010). A token that is valid in every way except that it is HS256,
// signed with a shared secret the way the removed legacy mode signed it, is
// refused by every kind of key set, including one built from the
// environment. The same claims signed with EdDSA pass, so the algorithm is
// the only reason for the refusal.
func TestHS256TokensAreRejectedByEveryVerifier(t *testing.T) {
	ctx := context.Background()
	sk := testKeys(t)
	good, err := manager(t, sk).Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, err := gojwt.NewParser().ParseUnverified(good, &Claims{})
	if err != nil {
		t.Fatal(err)
	}
	hs := gojwt.NewWithClaims(gojwt.SigningMethodHS256, parsed.Claims)
	hs.Header["kid"] = testKey.ID
	legacy, err := hs.SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}

	pub, _ := NewPublicKeys(testKey.Public())
	remote, err := NewRemoteKeys(RemoteOptions{URL: newJWKSServer(t, sk).srv.URL, MinInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	e := config.FromMap(map[string]string{"APP_ENV": "production", "JWT_PUBLIC_KEYS": testKey.Public().String()})
	fromEnv := VerifierKeysFromEnv(e, EnvOptions{})
	if e.Err() != nil {
		t.Fatal(e.Err())
	}
	for name, keys := range map[string]Keys{"signing keys": sk, "public keys": pub, "remote keys": remote, "keys from env": fromEnv} {
		m := manager(t, keys)
		if _, err := m.Verify(ctx, good); err != nil {
			t.Fatalf("%s: the EdDSA control token: %v", name, err)
		}
		if _, err := m.Verify(ctx, legacy); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("%s: HS256 token with a shared secret: %v, want ErrInvalidToken", name, err)
		}
	}
}

func TestKeyFormats(t *testing.T) {
	sk, err := ParseSigningKeys(testKey.String() + ", " + mustKey(t, "b").String())
	if err != nil {
		t.Fatal(err)
	}
	if got := sk.Public(); len(got) != 2 || got[0].ID != "test-1" {
		t.Fatalf("Public() = %v", got)
	}
	if _, err := ParsePublicKeys(testKey.Public().String()); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "nocolon", "bad id:AAAA", "k:not-base64!", "k:" + strings.Repeat("A", 8)} {
		_, err := ParseSigningKeys(bad)
		if err == nil {
			t.Errorf("ParseSigningKeys(%q) accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), "AAAA") || strings.Contains(err.Error(), "base64!") {
			t.Errorf("error leaks key material: %v", err)
		}
	}
	if _, err := NewSigningKeys(testKey, testKey); err == nil {
		t.Error("duplicate key ids accepted")
	}
}

func mustKey(t *testing.T, id string) SigningKey {
	t.Helper()
	k, err := GenerateSigningKey(id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// jwksServer serves the given key sets in turn and counts fetches.
type jwksServer struct {
	body  atomic.Value // []byte
	down  atomic.Bool
	calls atomic.Int32
	srv   *httptest.Server
}

func newJWKSServer(t *testing.T, sk *SigningKeys) *jwksServer {
	j := &jwksServer{}
	j.body.Store(sk.JWKS())
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.calls.Add(1)
		if j.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(j.body.Load().([]byte))
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func TestRemoteKeys(t *testing.T) {
	ctx := context.Background()
	sk := testKeys(t)
	j := newJWKSServer(t, sk)
	rk, err := NewRemoteKeys(RemoteOptions{URL: j.srv.URL, MinInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_700_000_000, 0)
	rk.now = func() time.Time { return clock }
	verifier := manager(t, rk)
	tok, _ := manager(t, sk).Issue(Subject{UserID: "u1"})

	for i := 0; i < 3; i++ {
		if _, err := verifier.Verify(ctx, tok); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	if n := j.calls.Load(); n != 1 {
		t.Fatalf("%d JWKS fetches for 3 verifications, want 1 (cached)", n)
	}

	// Forged kids cannot hammer the issuer: at most one fetch per MinInterval.
	forged := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, Claims{UserID: "x"})
	forged.Header["kid"] = "nope"
	fs, _ := forged.SignedString(testKey.Private)
	for i := 0; i < 5; i++ {
		clock = clock.Add(time.Second)
		if _, err := verifier.Verify(ctx, fs); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("unknown kid: %v", err)
		}
	}
	if n := j.calls.Load(); n != 1 {
		t.Fatalf("%d fetches after forged kids within MinInterval, want 1", n)
	}

	// A new key published by the issuer is picked up after MinInterval.
	next := mustKey(t, "test-2")
	rotated, _ := NewSigningKeys(next, testKey)
	j.body.Store(rotated.JWKS())
	newTok, _ := manager(t, rotated).Issue(Subject{UserID: "u2"})
	clock = clock.Add(time.Minute)
	if _, err := verifier.Verify(ctx, newTok); err != nil {
		t.Fatalf("token of a newly published key: %v", err)
	}

	// The issuer goes down: cached keys keep working, even when stale.
	j.down.Store(true)
	clock = clock.Add(time.Hour)
	if _, err := verifier.Verify(ctx, tok); err != nil {
		t.Fatalf("issuer down with cached keys: %v", err)
	}
}

func TestRemoteKeysFailClosedWithoutCache(t *testing.T) {
	j := newJWKSServer(t, testKeys(t))
	j.down.Store(true)
	rk, _ := NewRemoteKeys(RemoteOptions{URL: j.srv.URL})
	tok, _ := manager(t, testKeys(t)).Issue(Subject{UserID: "u1"})
	_, err := manager(t, rk).Verify(context.Background(), tok)
	if !errors.Is(err, ErrKeysUnavailable) || errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrKeysUnavailable (a 503, not a bad token)", err)
	}
}

func TestKeysFromEnv(t *testing.T) {
	env := func(m map[string]string) *config.Env { return config.FromMap(m) }

	// Issuer in dev without keys: a random key, usable for JWKS.
	e := env(map[string]string{"APP_ENV": "test"})
	k, sk := SigningKeysFromEnv(e, EnvOptions{})
	if e.Err() != nil || k == nil || sk == nil {
		t.Fatalf("dev issuer: %v", e.Err())
	}
	// Issuer outside dev must be configured.
	e = env(map[string]string{"APP_ENV": "production"})
	if SigningKeysFromEnv(e, EnvOptions{}); e.Err() == nil || !strings.Contains(e.Err().Error(), "JWT_SIGNING_KEYS") {
		t.Fatalf("prod issuer without keys: %v", e.Err())
	}
	e = env(map[string]string{"APP_ENV": "production", "JWT_SIGNING_KEYS": testKey.String()})
	if _, sk := SigningKeysFromEnv(e, EnvOptions{}); e.Err() != nil || sk.Public()[0].ID != "test-1" {
		t.Fatalf("prod issuer: %v", e.Err())
	}
	// Verifiers.
	e = env(map[string]string{"APP_ENV": "production", "JWT_PUBLIC_KEYS": testKey.Public().String()})
	if _, ok := VerifierKeysFromEnv(e, EnvOptions{}).(*PublicKeys); !ok || e.Err() != nil {
		t.Fatalf("public keys: %v", e.Err())
	}
	e = env(map[string]string{"APP_ENV": "production", "JWT_JWKS_URL": "http://auth/internal/jwks"})
	if VerifierKeysFromEnv(e, EnvOptions{}); e.Err() == nil || !strings.Contains(e.Err().Error(), "https") {
		t.Fatalf("plain JWKS URL outside dev: %v", e.Err())
	}
	e = env(map[string]string{"APP_ENV": "test", "JWT_JWKS_URL": "http://auth/internal/jwks", "JWT_PUBLIC_KEYS": testKey.Public().String()})
	if VerifierKeysFromEnv(e, EnvOptions{}); e.Err() == nil {
		t.Fatal("both sources accepted")
	}
	e = env(map[string]string{"APP_ENV": "test"})
	if VerifierKeysFromEnv(e, EnvOptions{}); e.Err() == nil {
		t.Fatal("a verifier without keys accepted")
	}
}

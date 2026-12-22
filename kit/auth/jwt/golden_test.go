package jwt

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Golden fixtures pin what a v1.0 issuer writes, so every v1.x verifier keeps reading it
// (docs/COMPATIBILITY.md, "Persisted and wire formats"): the token a v1.0 issuer signed
// (testdata/token.json), the key set it serves (testdata/jwks.json), and the header and claim
// names a token carries. The signing key is public test data built from a fixed seed in this file.
// A change that makes a test fail is a change to a format, which v1 does not make; if one is ever
// intended, regenerate with
//
//	go test ./auth/jwt -run TestGolden -update
//
// and read the diff as a breaking change.

var update = flag.Bool("update", false, "rewrite the golden fixtures in testdata/")

// goldenNow is inside the lifetime of the committed token.
var goldenNow = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

func goldenKeys(t *testing.T) *SigningKeys {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	// "kid:base64(seed)" is the JWT_SIGNING_KEYS format, so this also reads that format.
	keys, err := ParseSigningKeys("golden-1:" + base64.StdEncoding.EncodeToString(seed))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func goldenSubject() Subject {
	return Subject{
		UserID: "user-123", Role: "admin", TenantID: "tenant-9", Email: "a@example.com",
		AMR: []string{"otp"}, SID: "session-42", Client: "web",
	}
}

func goldenManager(t *testing.T, at time.Time) *Manager {
	t.Helper()
	m, err := New(Options{Keys: goldenKeys(t), Dev: true, Issuer: "weft-golden", AccessTTL: 15 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return at }
	return m
}

func golden(t *testing.T, name string, got []byte) []byte {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) // #nosec G304 -- fixed fixture path
	if err != nil {
		t.Fatalf("%v: run go test -run TestGolden -update to create it", err)
	}
	return want
}

// tokenFixture is the committed token. It is stored as its three segments, not as one string, so
// that secret scanners do not mistake a token signed with a public test key for a leaked one.
func tokenFixture(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}
	enc, err := json.MarshalIndent(map[string]string{"header": parts[0], "payload": parts[1], "signature": parts[2]}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]string
	if err := json.Unmarshal(golden(t, "token.json", append(enc, '\n')), &stored); err != nil {
		t.Fatal(err)
	}
	return stored["header"] + "." + stored["payload"] + "." + stored["signature"]
}

// segments decodes the header and payload of a compact token into generic maps.
func segments(t *testing.T, token string) (header, payload map[string]any) {
	t.Helper()
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}
	decode := func(s string) map[string]any {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return decode(parts[0]), decode(parts[1])
}

func names(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestGoldenJWKS: the key set a v1 issuer serves is byte for byte what v1.0 served.
func TestGoldenJWKS(t *testing.T) {
	got := goldenKeys(t).JWKS()
	want := golden(t, "jwks.json", got)
	if !bytes.Equal(bytes.TrimSpace(want), got) {
		t.Fatalf("JWKS changed:\n got: %s\nwant: %s", got, want)
	}
}

// TestGoldenTokenStillVerifies: a token signed by v1.0 is accepted today, with the same claims.
func TestGoldenTokenStillVerifies(t *testing.T) {
	signer := goldenManager(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	token, err := signer.Issue(goldenSubject())
	if err != nil {
		t.Fatal(err)
	}
	fixture := tokenFixture(t, token)

	// A verifier that holds only the public key set the issuer published, as a service would.
	pub, err := decodeJWKS(golden(t, "jwks.json", goldenKeys(t).JWKS()))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := NewPublicKeys(pub...)
	if err != nil {
		t.Fatal(err)
	}
	v, err := New(Options{Keys: keys, Dev: true, Issuer: "weft-golden"})
	if err != nil {
		t.Fatal(err)
	}
	v.now = func() time.Time { return goldenNow }

	c, err := v.Verify(context.Background(), fixture)
	if err != nil {
		t.Fatalf("the v1.0 token is refused: %v", err)
	}
	s := goldenSubject()
	if c.UserID != s.UserID || c.Role != s.Role || c.TenantID != s.TenantID || c.Email != s.Email ||
		!reflect.DeepEqual(c.AMR, s.AMR) || c.SID != s.SID || c.Client != s.Client || c.Issuer != "weft-golden" || c.ID == "" {
		t.Fatalf("claims read back differently: %+v", c)
	}
	if c.IssuedAt.Unix() != time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix() || c.ExpiresAt.Sub(c.IssuedAt.Time) != 15*time.Minute {
		t.Fatalf("times read back differently: iat %v exp %v", c.IssuedAt, c.ExpiresAt)
	}

	t.Run("it expires on schedule", func(t *testing.T) {
		v.now = func() time.Time { return goldenNow.Add(time.Hour) }
		if _, err := v.Verify(context.Background(), fixture); err != ErrExpiredToken {
			t.Fatalf("err = %v, want ErrExpiredToken", err)
		}
	})
	t.Run("a changed byte is refused", func(t *testing.T) {
		v.now = func() time.Time { return goldenNow }
		bad := []byte(fixture)
		bad[len(bad)-3] ^= 1
		if _, err := v.Verify(context.Background(), string(bad)); err == nil {
			t.Fatal("a token with a changed signature is accepted")
		}
	})
}

// TestGoldenTokenShape: a token issued today has the header and claim names v1.0 wrote.
func TestGoldenTokenShape(t *testing.T) {
	token, err := goldenManager(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).Issue(goldenSubject())
	if err != nil {
		t.Fatal(err)
	}
	gh, gp := segments(t, token)
	wh, wp := segments(t, tokenFixture(t, token))
	if !reflect.DeepEqual(names(gh), names(wh)) {
		t.Fatalf("header names changed: got %v, v1.0 had %v", names(gh), names(wh))
	}
	if gh["alg"] != "EdDSA" || gh["kid"] != "golden-1" || gh["typ"] != wh["typ"] {
		t.Fatalf("header values changed: %v", gh)
	}
	if !reflect.DeepEqual(names(gp), names(wp)) {
		t.Fatalf("claim names changed: got %v, v1.0 had %v", names(gp), names(wp))
	}
	for _, k := range []string{"user_id", "role", "tenant_id", "email", "amr", "sid", "client", "iss", "iat", "nbf", "exp"} {
		if !reflect.DeepEqual(gp[k], wp[k]) {
			t.Errorf("claim %q: got %v, v1.0 had %v", k, gp[k], wp[k])
		}
	}
}

// TestGoldenStoreKeys: the keys of the revocation markers in the shared store. Services of
// different v1.x versions share one store, so a renamed key would let a revoked token through.
func TestGoldenStoreKeys(t *testing.T) {
	for name, c := range map[string][2]string{
		"token denylist":       {keyDenylist, "jwt:denylist:"},
		"session denylist":     {keySession, "jwt:sid:"},
		"user invalidated-at":  {keyUserBefore, "jwt:invalidated_before:"},
		"store generation key": {keyGeneration, "jwt:store_generation"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s key is %q, v1.0 used %q", name, c[0], c[1])
		}
	}
}

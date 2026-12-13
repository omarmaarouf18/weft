package jwt

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

// The files in testdata/golden-v1 were written by v1.0 and are never
// regenerated (see its README). These tests fail on any change to the key,
// JWKS, token or revocation-marker formats.

// goldenIssued is when token.txt was issued; goldenNow is inside its lifetime.
var (
	goldenIssued = time.Date(2026, 12, 13, 12, 0, 10, 0, time.UTC)
	goldenNow    = goldenIssued.Add(10 * time.Second)
)

const goldenIssuer = "https://auth.example.test"

func golden(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/golden-v1/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// goldenToken is the token v1.0 issued, put back together from its parts:
// the header and payload JSON exactly as signed, and the signature.
func goldenToken(t *testing.T) string {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(golden(t, "token_header.json"))) + "." + enc([]byte(golden(t, "token_payload.json"))) + "." + golden(t, "token_signature.txt")
}

func goldenClaims(t *testing.T) Claims {
	t.Helper()
	var c Claims
	if err := json.Unmarshal([]byte(golden(t, "token_payload.json")), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGoldenKeyFormats(t *testing.T) {
	signing, err := ParseSigningKeys(golden(t, "signing_keys.txt"))
	if err != nil {
		t.Fatalf("JWT_SIGNING_KEYS written by v1.0: %v", err)
	}
	pub := signing.Public()
	if len(pub) != 1 || pub[0].String() != golden(t, "public_keys.txt") {
		t.Errorf("public key of the v1.0 signing key = %v, want %s", pub, golden(t, "public_keys.txt"))
	}
	if _, err := ParsePublicKeys(golden(t, "public_keys.txt")); err != nil {
		t.Errorf("JWT_PUBLIC_KEYS written by v1.0: %v", err)
	}
	if got := string(signing.JWKS()); got != golden(t, "jwks.json") {
		t.Errorf("JWKS layout changed:\n got %s\nwant %s", got, golden(t, "jwks.json"))
	}
	decoded, err := decodeJWKS([]byte(golden(t, "jwks.json")))
	if err != nil || !reflect.DeepEqual(decoded, pub) {
		t.Errorf("JWKS written by v1.0 reads as %v, %v; want %v", decoded, err, pub)
	}
}

// TestGoldenTokenIsStillAccepted: a token issued by v1.0 verifies, with every
// claim intact, against each way a service gets the public key.
func TestGoldenTokenIsStillAccepted(t *testing.T) {
	signing, _ := ParseSigningKeys(golden(t, "signing_keys.txt"))
	public, _ := ParsePublicKeys(golden(t, "public_keys.txt"))
	fromJWKS, err := decodeJWKS([]byte(golden(t, "jwks.json")))
	if err != nil {
		t.Fatal(err)
	}
	jwksKeys, _ := NewPublicKeys(fromJWKS...)
	want := goldenClaims(t)
	for name, keys := range map[string]Keys{"signing keys": signing, "public keys": public, "JWKS": jwksKeys} {
		m, err := New(Options{Keys: keys, Dev: true, Issuer: goldenIssuer})
		if err != nil {
			t.Fatal(err)
		}
		m.now = func() time.Time { return goldenNow }
		got, err := m.Verify(context.Background(), goldenToken(t))
		if err != nil {
			t.Errorf("%s: the v1.0 token is refused: %v", name, err)
			continue
		}
		if !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: claims = %+v, want %+v", name, *got, want)
		}
	}
}

// TestGoldenTokenLayoutIsUnchanged: a token issued now for the same subject at
// the same time has the same header and the same payload bytes, the random
// token id aside.
func TestGoldenTokenLayoutIsUnchanged(t *testing.T) {
	keys, _ := ParseSigningKeys(golden(t, "signing_keys.txt"))
	m, err := New(Options{Keys: keys, Dev: true, Issuer: goldenIssuer})
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return goldenIssued }
	c := goldenClaims(t)
	tok, err := m.Issue(Subject{UserID: c.UserID, Role: c.Role, TenantID: c.TenantID, Email: c.Email, AMR: c.AMR, SID: c.SID, Client: c.Client})
	if err != nil {
		t.Fatal(err)
	}
	gotHeader, gotPayload := segments(t, tok)
	wantHeader, wantPayload := []byte(golden(t, "token_header.json")), []byte(golden(t, "token_payload.json"))
	if !bytes.Equal(gotHeader, wantHeader) {
		t.Errorf("header changed:\n got %s\nwant %s", gotHeader, wantHeader)
	}
	var fresh Claims
	_ = json.Unmarshal(gotPayload, &fresh)
	gotPayload = bytes.Replace(gotPayload, []byte(fresh.ID), []byte(c.ID), 1)
	if !bytes.Equal(gotPayload, wantPayload) {
		t.Errorf("payload changed:\n got %s\nwant %s", gotPayload, wantPayload)
	}
}

func segments(t *testing.T, tok string) (header, payload []byte) {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	payload, err = base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	return header, payload
}

// TestGoldenRevocationMarkers: revoking the v1.0 token today writes the same
// store keys and values v1.0 wrote, and each marker v1.0 wrote still revokes.
func TestGoldenRevocationMarkers(t *testing.T) {
	var want map[string]string
	if err := json.Unmarshal([]byte(golden(t, "revocation_markers.json")), &want); err != nil {
		t.Fatal(err)
	}
	keys, _ := ParseSigningKeys(golden(t, "signing_keys.txt"))
	ctx := context.Background()
	manager := func(st kv.Store) *Manager {
		m, err := New(Options{Keys: keys, Store: st, Issuer: goldenIssuer, EventsChannel: "-"})
		if err != nil {
			t.Fatal(err)
		}
		m.now = func() time.Time { return goldenNow }
		m.sleep = func(context.Context, time.Duration) {}
		return m
	}

	t.Run("written", func(t *testing.T) {
		st := kv.NewMemory(kv.MemoryOptions{})
		if err := st.Set(ctx, keyGeneration, []byte(want[keyGeneration]), 0); err != nil {
			t.Fatal(err)
		}
		m := manager(st)
		c := goldenClaims(t)
		if err := m.RevokeToken(ctx, goldenToken(t)); err != nil {
			t.Fatal(err)
		}
		if err := m.RevokeSession(ctx, c.SID); err != nil {
			t.Fatal(err)
		}
		if err := m.RevokeAllUserTokens(ctx, c.UserID); err != nil {
			t.Fatal(err)
		}
		for k, v := range want {
			got, ok, err := st.Get(ctx, k)
			if err != nil || !ok || string(got) != v {
				t.Errorf("store key %s = %q (found %v, %v), want %q", k, got, ok, err, v)
			}
		}
	})

	for k := range want {
		if k == keyGeneration {
			continue
		}
		t.Run("read "+k, func(t *testing.T) {
			st := kv.NewMemory(kv.MemoryOptions{})
			for _, key := range []string{keyGeneration, k} {
				if err := st.Set(ctx, key, []byte(want[key]), time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			m := manager(st)
			if _, err := m.Verify(ctx, goldenToken(t)); !errors.Is(err, ErrTokenRevoked) && !errors.Is(err, ErrSessionRevoked) {
				t.Errorf("with only %s from v1.0, the token verifies with %v, want it revoked", k, err)
			}
		})
	}

	t.Run("generation only", func(t *testing.T) {
		st := kv.NewMemory(kv.MemoryOptions{})
		_ = st.Set(ctx, keyGeneration, []byte(want[keyGeneration]), 0)
		if _, err := manager(st).Verify(ctx, goldenToken(t)); err != nil {
			t.Errorf("the v1.0 generation marker refuses a token issued after it: %v", err)
		}
	})
}

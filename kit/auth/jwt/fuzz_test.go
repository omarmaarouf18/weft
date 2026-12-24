package jwt

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/omarmaarouf18/weft/kit/kv"
)

// Everything the fuzz targets sign is a pure function of these constants
// (Ed25519 signatures are deterministic). It has to be: `go test -fuzz` runs
// the target in several processes, and a seed made by one of them must still
// be a valid token in the others.
var (
	fuzzNow  = time.Unix(1_700_000_000, 0)
	fuzzKey  = SigningKey{ID: "fuzz-2", Private: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))}
	fuzzPrev = SigningKey{ID: "fuzz-1", Private: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))}
)

// fuzzVerifier is a production-mode Manager at fuzzNow whose store has a
// generation, so Verify never waits for a new one.
func fuzzVerifier(f *testing.F) *Manager {
	f.Helper()
	keys, err := NewPublicKeys(fuzzKey.Public(), fuzzPrev.Public())
	if err != nil {
		f.Fatal(err)
	}
	st := kv.NewMemory(kv.MemoryOptions{})
	if err := st.Set(context.Background(), keyGeneration, []byte("1"), 0); err != nil {
		f.Fatal(err)
	}
	m, err := New(Options{Keys: keys, Store: st, Issuer: "core"})
	if err != nil {
		f.Fatal(err)
	}
	m.now = func() time.Time { return fuzzNow }
	return m
}

func fuzzToken(f *testing.F, k SigningKey, issued time.Time) string {
	f.Helper()
	t := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, Claims{
		UserID: "u1", Role: "user", Email: "u1@example.com", SID: "s1",
		RegisteredClaims: gojwt.RegisteredClaims{
			Issuer: "core", ID: "jti-" + k.ID,
			IssuedAt: gojwt.NewNumericDate(issued), NotBefore: gojwt.NewNumericDate(issued),
			ExpiresAt: gojwt.NewNumericDate(issued.Add(DefaultAccessTTL)),
		},
	})
	t.Header["kid"] = k.ID
	s, err := t.SignedString(k.Private)
	if err != nil {
		f.Fatal(err)
	}
	return s
}

// signedPart is header.payload, the bytes the signature covers.
func signedPart(token string) string {
	i := strings.LastIndexByte(token, '.')
	if i < 0 {
		return token
	}
	return token[:i]
}

// FuzzVerify feeds Verify arbitrary token strings. The fuzzer has no key, so
// the only acceptable tokens are the ones signed here: anything else that
// verifies is a forgery.
func FuzzVerify(f *testing.F) {
	m := fuzzVerifier(f)
	current := fuzzToken(f, fuzzKey, fuzzNow)
	previous := fuzzToken(f, fuzzPrev, fuzzNow)
	expired := fuzzToken(f, fuzzKey, fuzzNow.Add(-time.Hour))
	valid := map[string]bool{signedPart(current): true, signedPart(previous): true}

	enc := base64.RawURLEncoding.EncodeToString
	payload := strings.Split(current, ".")[1]
	for _, s := range []string{
		current, previous, expired,
		"", ".", "..", "...", "a.b.c", current + ".", current + "x", signedPart(current) + ".",
		enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + payload + ".",
		enc([]byte(`{"alg":"HS256","kid":"fuzz-2"}`)) + "." + payload + ".AAAA",
		enc([]byte(`{"alg":"EdDSA","kid":7}`)) + "." + payload + ".AAAA",
		enc([]byte(`{"alg":null}`)) + "." + enc([]byte(`null`)) + ".",
		enc([]byte(`null`)) + "." + enc([]byte(`null`)) + "." + enc([]byte(`null`)),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, token string) {
		c, err := m.Verify(context.Background(), token)
		switch {
		case err == nil:
			if c == nil || !valid[signedPart(token)] {
				t.Fatalf("accepted a token nobody signed: %q (claims %+v)", token, c)
			}
		case errors.Is(err, ErrExpiredToken):
			if c == nil || signedPart(token) != signedPart(expired) {
				t.Fatalf("a token nobody signed is reported as expired, so refreshable: %q", token)
			}
		default:
			if c != nil {
				t.Fatalf("error %v came with claims %+v", err, c)
			}
		}
	})
}

// FuzzVerifySignedPayload signs an arbitrary payload with a trusted key, so
// the fuzzer reaches the claims decoding and time checks that FuzzVerify's
// input almost never gets past the signature to see.
func FuzzVerifySignedPayload(f *testing.F) {
	m := fuzzVerifier(f)
	for _, s := range []string{
		`{"user_id":"u1","iss":"core","iat":1700000000,"exp":1700000900}`,
		`{"user_id":"u1","iss":"core","iat":1699990000,"exp":1699990900}`,
		`{"iss":"core","nbf":1800000000,"exp":1900000000}`,
		`{"iss":"core","exp":1e300}`, `{"iss":"core","exp":-1e300}`, `{"iss":"core","exp":1700000000.5}`,
		`{"iss":"core","exp":"soon"}`, `{"iss":"other"}`, `{"iss":["core"]}`, `{"iss":"core","aud":[1]}`,
		`{"iss":"core","amr":null,"iat":null}`, `{}`, `null`, `[]`, `"core"`, ``, `{`,
	} {
		f.Add([]byte(s))
	}
	enc := base64.RawURLEncoding.EncodeToString
	header := enc([]byte(`{"alg":"EdDSA","typ":"JWT","kid":"` + fuzzKey.ID + `"}`))
	f.Fuzz(func(t *testing.T, payload []byte) {
		signed := header + "." + enc(payload)
		c, err := m.Verify(context.Background(), signed+"."+enc(ed25519.Sign(fuzzKey.Private, []byte(signed))))
		if err != nil {
			if (c != nil) != errors.Is(err, ErrExpiredToken) {
				t.Fatalf("claims %+v with error %v", c, err)
			}
			return
		}
		if c == nil {
			t.Fatal("accepted without claims")
		}
		if c.Issuer != "core" {
			t.Fatalf("accepted issuer %q", c.Issuer)
		}
		if c.ExpiresAt != nil && !fuzzNow.Before(c.ExpiresAt.Time) {
			t.Fatalf("accepted a token that expired at %v", c.ExpiresAt)
		}
		if c.NotBefore != nil && fuzzNow.Before(c.NotBefore.Time) {
			t.Fatalf("accepted a token not valid before %v", c.NotBefore)
		}
	})
}

// FuzzDecodeJWKS: whatever the JWKS endpoint answers, every key that comes
// out is a usable Ed25519 key with a valid id, and survives a round trip.
func FuzzDecodeJWKS(f *testing.F) {
	f.Add(encodeJWKS([]PublicKey{fuzzKey.Public(), fuzzPrev.Public()}))
	x := base64.RawURLEncoding.EncodeToString(fuzzKey.Public().Key)
	for _, s := range []string{
		``, `null`, `{}`, `[]`, `{"keys":null}`, `{"keys":[]}`, `{"keys":[null]}`, `{"keys":{}}`,
		`{"keys":[{"kty":"RSA","n":"AQ","e":"AQAB","kid":"r"}]}`,
		`{"keys":[{"kty":"OKP","crv":"X25519","x":"` + x + `","kid":"a"}]}`,
		`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"AA","kid":"a"}]}`,
		`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"` + x + `","kid":""}]}`,
		`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"` + x + `","kid":"a","use":"enc"}]}`,
		`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"` + x + `","kid":"a"},{"kty":"OKP","crv":"Ed25519","x":"` + x + `","kid":"a"}]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		keys, err := decodeJWKS(body)
		if err != nil {
			if keys != nil {
				t.Fatalf("error %v came with keys %v", err, keys)
			}
			return
		}
		if len(keys) == 0 {
			t.Fatal("no error and no keys: the verifier would replace its cache with nothing")
		}
		for _, k := range keys {
			if len(k.Key) != ed25519.PublicKeySize || validKID(k.ID) != nil {
				t.Fatalf("unusable key %+v", k)
			}
		}
		again, err := decodeJWKS(encodeJWKS(keys))
		if err != nil || len(again) != len(keys) {
			t.Fatalf("round trip: %d keys, then %d, %v", len(keys), len(again), err)
		}
		for i := range keys {
			if again[i].ID != keys[i].ID || !again[i].Key.Equal(keys[i].Key) {
				t.Fatalf("round trip changed key %d: %v, then %v", i, keys[i], again[i])
			}
		}
	})
}

// FuzzParseKeys covers JWT_SIGNING_KEYS and JWT_PUBLIC_KEYS: an accepted
// signing key set can sign, and its public half, written in the
// JWT_PUBLIC_KEYS format, verifies under the same key ids.
func FuzzParseKeys(f *testing.F) {
	for _, s := range []string{
		fuzzKey.String(), fuzzKey.String() + "," + fuzzPrev.String(), " " + fuzzKey.String() + " ,, ",
		fuzzKey.String() + "," + fuzzKey.String(), fuzzKey.Public().String(),
		"", ",", ":", "a", "a:", ":AAAA", "a:AAAA", "a b:AAAA", "a:not base64", strings.Repeat("k", 65) + ":AAAA",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if pub, err := ParsePublicKeys(s); err == nil {
			if len(pub.keys) == 0 {
				t.Fatal("ParsePublicKeys accepted a value without keys")
			}
			for id, k := range pub.keys {
				if validKID(id) != nil || len(k) != ed25519.PublicKeySize {
					t.Fatalf("ParsePublicKeys accepted %q: %x", id, k)
				}
			}
		} else if pub != nil {
			t.Fatalf("ParsePublicKeys: error %v came with keys", err)
		}

		sk, err := ParseSigningKeys(s)
		if err != nil {
			if sk != nil {
				t.Fatalf("ParseSigningKeys: error %v came with keys", err)
			}
			return
		}
		var items []string
		for _, k := range sk.Public() {
			items = append(items, k.String())
		}
		pub, err := ParsePublicKeys(strings.Join(items, ","))
		if err != nil {
			t.Fatalf("the public half of an accepted key set does not parse: %v", err)
		}
		kid, method, key, ok := sk.signer()
		if !ok {
			t.Fatal("an accepted signing key set cannot sign")
		}
		sig, err := method.Sign("payload", key)
		if err != nil {
			t.Fatal(err)
		}
		vk, err := pub.verifyKey(context.Background(), method.Alg(), kid)
		if err != nil {
			t.Fatal(err)
		}
		if err := method.Verify("payload", sig, vk); err != nil {
			t.Fatalf("signature of key %s: %v", kid, err)
		}
	})
}

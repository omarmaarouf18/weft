package testutil

import (
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
)

// Tokens is a throwaway Ed25519 issuer for tests of services that verify
// tokens: give the service PublicKeys as JWT_PUBLIC_KEYS and sign requests
// with Issue (or Token). IssueClaims signs any claims, invalid ones
// included, so a test can prove the verifier refuses them; it lives here so
// that production code, which never imports testutil, cannot call it.
type Tokens struct {
	*jwt.Manager
	PublicKeys string
	key        *jwt.SigningKey // a pointer keeps Tokens comparable
}

// NewTokens generates a fresh key and an issuer that signs with it.
func NewTokens(t testing.TB) *Tokens {
	t.Helper()
	k, err := jwt.GenerateSigningKey("test")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := jwt.NewSigningKeys(k)
	if err != nil {
		t.Fatal(err)
	}
	m, err := jwt.New(jwt.Options{Keys: keys, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	return &Tokens{Manager: m, PublicKeys: k.Public().String(), key: &k}
}

// Token signs an access token for userID, failing the test on error.
func (tk *Tokens) Token(t testing.TB, userID string) string {
	t.Helper()
	tok, err := tk.Issue(jwt.Subject{UserID: userID})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Claims returns the claims Issue would sign for userID now: a starting
// point to change (an expiry in the past, another role, another issuer)
// before IssueClaims.
func (tk *Tokens) Claims(userID string) jwt.Claims {
	now := time.Now()
	return jwt.Claims{
		UserID: userID,
		RegisteredClaims: gojwt.RegisteredClaims{
			ExpiresAt: gojwt.NewNumericDate(now.Add(tk.AccessTTL())),
			IssuedAt:  gojwt.NewNumericDate(now),
			NotBefore: gojwt.NewNumericDate(now),
			ID:        "test-" + ID("jti"),
		},
	}
}

// IssueClaims signs c exactly as given with tk's key and key id, without
// the checks Issue makes: an expired token, a missing user id or a wrong
// role come out as a validly signed token.
func (tk *Tokens) IssueClaims(t testing.TB, c jwt.Claims) string {
	t.Helper()
	tok := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = tk.key.ID
	out, err := tok.SignedString(tk.key.Private)
	if err != nil {
		t.Fatalf("testutil: sign claims: %v", err)
	}
	return out
}

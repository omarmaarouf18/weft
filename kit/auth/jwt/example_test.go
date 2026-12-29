package jwt_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/kv"
)

func Example() {
	ctx := context.Background()
	store := kv.NewMemory(kv.MemoryOptions{})

	key, err := jwt.GenerateSigningKey("k1")
	if err != nil {
		panic(err)
	}
	signingKeys, err := jwt.NewSigningKeys(key)
	if err != nil {
		panic(err)
	}
	issuer, err := jwt.New(jwt.Options{
		Keys:   signingKeys,
		Store:  store,
		Issuer: "auth",
		Dev:    true,
	})
	if err != nil {
		panic(err)
	}

	// Services that only verify tokens hold only the public keys.
	publicKeys, err := jwt.NewPublicKeys(key.Public())
	if err != nil {
		panic(err)
	}
	verifier, err := jwt.New(jwt.Options{
		Keys:   publicKeys,
		Store:  store,
		Issuer: "auth",
		Dev:    true,
	})
	if err != nil {
		panic(err)
	}

	token, err := issuer.Issue(jwt.Subject{
		UserID:   "alice",
		Role:     "member",
		TenantID: "acme",
		SID:      "sess-1",
	})
	if err != nil {
		panic(err)
	}

	claims, err := verifier.Verify(ctx, token)
	if err != nil {
		panic(err)
	}
	fmt.Println(claims.UserID, claims.Role, claims.TenantID)

	if err := issuer.RevokeToken(ctx, token); err != nil {
		panic(err)
	}
	_, err = verifier.Verify(ctx, token)
	fmt.Println(errors.Is(err, jwt.ErrTokenRevoked))
	// Output:
	// alice member acme
	// true
}

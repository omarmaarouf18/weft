package redis_test

// Token revocation on top of the Redis key-value store, through a flush of
// the whole database (FLUSHALL, or a failover to an empty replica). The
// revocation markers vanish with it; revoked tokens must stay refused.
// Issue #46. The miniredis test always runs; the real-Redis one is in
// real_redis_test.go.

import (
	"context"
	"errors"
	"testing"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	goredis "github.com/redis/go-redis/v9"
)

func TestRevocationSurvivesFlush(t *testing.T) {
	mr := miniredis.RunT(t)
	checkRevocationSurvivesFlush(t, client(t, mr), func() { mr.FlushAll() })
}

// checkRevocationSurvivesFlush runs an issuer and a verifier, as two
// services, on one Redis. flush wipes the server.
func checkRevocationSurvivesFlush(t *testing.T, rdb *goredis.Client, flush func()) {
	t.Helper()
	ctx := context.Background()

	key, err := jwt.GenerateSigningKey("flush-test")
	if err != nil {
		t.Fatal(err)
	}
	signing, err := jwt.NewSigningKeys(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := jwt.NewPublicKeys(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := jwt.New(jwt.Options{Keys: signing, Store: weftredis.NewKV(rdb, "weft:"), EventsChannel: "-"})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := jwt.New(jwt.Options{Keys: public, Store: weftredis.NewKV(rdb, "weft:"), EventsChannel: "-"})
	if err != nil {
		t.Fatal(err)
	}

	signedOut, err := issuer.Issue(jwt.Subject{UserID: "alice", SID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := issuer.Issue(jwt.Subject{UserID: "bob", SID: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := issuer.RevokeSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(ctx, signedOut); !errors.Is(err, jwt.ErrSessionRevoked) {
		t.Fatalf("before the flush: %v, want ErrSessionRevoked", err)
	}
	if _, err := verifier.Verify(ctx, other); err != nil {
		t.Fatalf("before the flush: %v", err)
	}

	flush()

	if _, err := verifier.Verify(ctx, signedOut); !errors.Is(err, jwt.ErrTokenRevoked) {
		t.Fatalf("signed-out token after the flush: %v, want it refused", err)
	}
	if _, err := verifier.Verify(ctx, other); !errors.Is(err, jwt.ErrStoreReset) {
		t.Fatalf("other token after the flush: %v, want ErrStoreReset (sign in again)", err)
	}

	fresh, err := issuer.Issue(jwt.Subject{UserID: "alice", SID: "s3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(ctx, fresh); err != nil {
		t.Fatalf("sign-in after the flush: %v", err)
	}
	if _, err := verifier.Verify(ctx, signedOut); !errors.Is(err, jwt.ErrTokenRevoked) {
		t.Fatalf("signed-out token after the new sign-in: %v", err)
	}
	if err := issuer.RevokeSession(ctx, "s3"); err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(ctx, fresh); !errors.Is(err, jwt.ErrSessionRevoked) {
		t.Fatalf("revocation after the flush: %v, want ErrSessionRevoked", err)
	}
}

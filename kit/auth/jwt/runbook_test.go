package jwt

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
)

// TestRunbookTokenSigningKeys follows docs/OPERATIONS.md "Rotating keys",
// token signing, step by step, with what an operator really changes: the
// JWT_SIGNING_KEYS of the auth instances (two of them, rolled one at a
// time), the JWT_PUBLIC_KEYS of a verifier with fixed keys, and a verifier
// on JWT_JWKS_URL. At each step every token that should work works, and
// tokens that should not (a removed key, a verifier skipped by the order
// of steps) are refused.
func TestRunbookTokenSigningKeys(t *testing.T) {
	ctx := context.Background()
	clock := time.Unix(1_765_000_000, 0)
	now := func() time.Time { return clock }
	oldKey, newKey := mustKey(t, "k20261201"), mustKey(t, "k20261213")
	jwks := newJWKSServer(t, mustSigningKeys(t, oldKey))

	// auth is one auth instance configured with JWT_SIGNING_KEYS. The JWKS
	// endpoint serves the key set of the instance deployed last.
	auth := func(signing string) *Manager {
		t.Helper()
		env := config.FromMap(map[string]string{"APP_ENV": "production", "JWT_SIGNING_KEYS": signing})
		keys, sk := SigningKeysFromEnv(env, EnvOptions{})
		if err := env.Err(); err != nil {
			t.Fatal(err)
		}
		jwks.body.Store(sk.JWKS())
		m := manager(t, keys)
		m.now = now
		return m
	}
	// fixed is a verifier with JWT_PUBLIC_KEYS.
	fixed := func(public string) *Manager {
		t.Helper()
		env := config.FromMap(map[string]string{"APP_ENV": "production", "JWT_PUBLIC_KEYS": public})
		keys := VerifierKeysFromEnv(env, EnvOptions{})
		if err := env.Err(); err != nil {
			t.Fatal(err)
		}
		m := manager(t, keys)
		m.now = now
		return m
	}
	env := config.FromMap(map[string]string{"APP_ENV": "test", "JWT_JWKS_URL": jwks.srv.URL})
	rk := VerifierKeysFromEnv(env, EnvOptions{}).(*RemoteKeys)
	rk.now = now
	remote := manager(t, rk)
	remote.now = now

	accepts := func(step, who string, m *Manager, tok string) {
		t.Helper()
		if _, err := m.Verify(ctx, tok); err != nil {
			t.Fatalf("%s: %s refused a token it must accept: %v", step, who, err)
		}
	}
	refuses := func(step, who string, m *Manager, tok string, want error) {
		t.Helper()
		if _, err := m.Verify(ctx, tok); !errors.Is(err, want) {
			t.Fatalf("%s: %s: %v, want %v", step, who, err, want)
		}
	}
	issue := func(m *Manager) string {
		t.Helper()
		tok, err := m.Issue(Subject{UserID: "u1"})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	old, next := oldKey.String(), newKey.String()
	oldPub, newPub := oldKey.Public().String(), newKey.Public().String()

	// Before: every instance signs with the old key.
	auth1, auth2 := auth(old), auth(old)
	pubVerifier := fixed(oldPub)
	before := issue(auth1)
	for who, m := range map[string]*Manager{"auth2": auth2, "JWT_PUBLIC_KEYS verifier": pubVerifier, "JWKS verifier": remote} {
		accepts("before", who, m, before)
	}

	// Step 1: the new key goes in second on every auth instance and into
	// JWT_PUBLIC_KEYS. The old key still signs, so instances not yet
	// rolled and verifiers not yet updated keep working; the JWKS already
	// publishes the new key.
	auth1 = auth(old + "," + next)
	step1 := issue(auth1)
	for who, m := range map[string]*Manager{"auth2 (not rolled yet)": auth2, "JWT_PUBLIC_KEYS verifier (not updated yet)": pubVerifier, "JWKS verifier": remote} {
		accepts("step 1, mid-rollout", who, m, step1)
	}
	auth2 = auth(old + "," + next)
	pubVerifier = fixed(oldPub + "," + newPub)

	// Step 2, once step 1 is everywhere: the new key moves first. During
	// this rollout both instances accept tokens of both keys, and the JWKS
	// verifier learns the new key from the unknown key id (at most once a
	// MinInterval: it fetched the set on its first verification above).
	clock = clock.Add(time.Minute)
	auth1 = auth(next + "," + old)
	step2 := issue(auth1)
	for who, m := range map[string]*Manager{"auth1": auth1, "auth2 (not rolled yet)": auth2, "JWT_PUBLIC_KEYS verifier": pubVerifier, "JWKS verifier": remote} {
		accepts("step 2, mid-rollout", who, m, step2)
		accepts("step 2, mid-rollout", who, m, before)
	}
	auth2 = auth(next + "," + old)

	// The order matters. Had the new key gone first in a single step, an
	// instance not rolled yet, and a verifier whose JWT_PUBLIC_KEYS lack the
	// new key, would refuse every token the rolled instance signs.
	refuses("single-step rollout", "an auth instance with only the old key", auth(old), step2, ErrInvalidToken)
	refuses("single-step rollout", "JWT_PUBLIC_KEYS without the new key", fixed(oldPub), step2, ErrInvalidToken)
	jwks.body.Store(mustSigningKeys(t, newKey, oldKey).JWKS()) // auth(old) above replaced what the JWKS serves
	// And removing the old key before the longest access-token lifetime
	// has passed refuses tokens that are still valid.
	refuses("old key removed too early", "a verifier with only the new key", fixed(newPub), before, ErrInvalidToken)

	// Step 3: after the longest access-token lifetime every token of the old
	// key has expired, so removing it everywhere refuses nothing valid.
	clock = clock.Add(MaxAccessTTL)
	for who, m := range map[string]*Manager{"auth2": auth2, "JWT_PUBLIC_KEYS verifier": pubVerifier, "JWKS verifier": remote} {
		refuses("step 3, before removal", who, m, before, ErrExpiredToken)
	}
	auth1, auth2 = auth(next), auth(next)
	pubVerifier = fixed(newPub)
	after := issue(auth1)
	for who, m := range map[string]*Manager{"auth2": auth2, "JWT_PUBLIC_KEYS verifier": pubVerifier, "JWKS verifier": remote} {
		accepts("step 3", who, m, after)
	}
	// The removed key signs nothing anyone accepts any more, even a fresh
	// token (a leaked old key is useless once removed).
	leaked := manager(t, mustSigningKeys(t, oldKey))
	leaked.now = now
	forged := issue(leaked)
	for who, m := range map[string]*Manager{"auth2": auth2, "JWT_PUBLIC_KEYS verifier": pubVerifier} {
		refuses("step 3", who, m, forged, ErrInvalidToken)
	}
	// A JWKS verifier caches the key set for MaxAge (10 minutes by
	// default) and fetched it last while the old key was still published,
	// so it keeps the old key until that cache ages out. The runbook says
	// so: after a leak, restart JWKS verifiers or wait out the cache.
	accepts("step 3, JWKS cache still fresh", "JWKS verifier", remote, forged)
	clock = clock.Add(10 * time.Minute)
	forged = issue(leaked)
	refuses("step 3, JWKS cache aged out", "JWKS verifier", remote, forged, ErrInvalidToken)
}

func mustSigningKeys(t *testing.T, keys ...SigningKey) *SigningKeys {
	t.Helper()
	sk, err := NewSigningKeys(keys...)
	if err != nil {
		t.Fatal(err)
	}
	return sk
}

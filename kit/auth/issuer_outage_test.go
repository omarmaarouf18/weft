package auth

// Issuer outage: services verify tokens with the public keys they fetch from
// the auth service's JWKS endpoint (ADR 0006). docs/SECURITY.md promises:
//
//	keys unavailable (JWKS unreachable, nothing cached) -> 503
//	cached keys keep working while the issuer is down
//
// These tests kill and restart a real listener (connection refused and
// connection reset, not a canned HTTP 503) under a verifier that is never
// rebuilt, and check what RequireUser answers throughout.

import (
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/kv"
)

// issuerProcess serves a JWKS on a fixed local address that can be killed
// and started again, like the auth service restarting.
type issuerProcess struct {
	t    *testing.T
	addr string
	keys atomic.Pointer[jwt.SigningKeys]
	srv  *http.Server
}

func newIssuerProcess(t *testing.T, keys *jwt.SigningKeys) *issuerProcess {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &issuerProcess{t: t, addr: ln.Addr().String()}
	p.keys.Store(keys)
	_ = ln.Close() // the port stays ours to reuse; the issuer starts down
	t.Cleanup(p.Kill)
	return p
}

func (p *issuerProcess) URL() string { return "http://" + p.addr + "/internal/jwks" }

// Start brings the issuer up with its current key set.
func (p *issuerProcess) Start() {
	p.t.Helper()
	var ln net.Listener
	var err error
	for i := 0; i < 50; i++ {
		if ln, err = net.Listen("tcp", p.addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		p.t.Fatalf("issuer restart on %s: %v", p.addr, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/jwks", func(w http.ResponseWriter, r *http.Request) {
		p.keys.Load().JWKSHandler().ServeHTTP(w, r)
	})
	p.srv = &http.Server{Handler: mux}
	go func() { _ = p.srv.Serve(ln) }()
}

// Kill drops the listener and every connection: the issuer process died.
func (p *issuerProcess) Kill() {
	if p.srv != nil {
		_ = p.srv.Close()
		p.srv = nil
	}
}

func generateKey(t *testing.T, id string) jwt.SigningKey {
	t.Helper()
	k, err := jwt.GenerateSigningKey(id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func keySet(t *testing.T, ks ...jwt.SigningKey) *jwt.SigningKeys {
	t.Helper()
	sk, err := jwt.NewSigningKeys(ks...)
	if err != nil {
		t.Fatal(err)
	}
	return sk
}

func TestIssuerOutageFailsClosedAndRecovers(t *testing.T) {
	discard := slog.New(slog.DiscardHandler)
	k1, k2 := generateKey(t, "k1"), generateKey(t, "k2")
	oldKeys := keySet(t, k1)
	issuer := newIssuerProcess(t, oldKeys)
	// The auth service and the verifier share one revocation store, as they
	// do in production (jwt.Options.Store).
	store := kv.NewMemory(kv.MemoryOptions{})
	newManager := func(keys jwt.Keys) *jwt.Manager {
		m, err := jwt.New(jwt.Options{Keys: keys, Store: store, Logger: discard})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// MaxAge and MinInterval are short so that an outage outlives the cache
	// and a rotation is noticed quickly; the defaults only scale them up.
	remote, err := jwt.NewRemoteKeys(jwt.RemoteOptions{URL: issuer.URL(), MaxAge: 50 * time.Millisecond, MinInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	verifier := newManager(remote)
	var reached atomic.Int32
	h := RequireUser(verifier, UserOptions{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	status := func(tok string) int {
		return do(h, "/me", map[string]string{"Authorization": "Bearer " + tok}).Code
	}
	issue := func(keys *jwt.SigningKeys, user string) string {
		tok, err := newManager(keys).Issue(jwt.Subject{UserID: user})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	tok := issue(oldKeys, "u1")

	// The issuer has not started yet: nothing cached, so no token can be
	// verified, and the answer says "unavailable", not "your token is bad".
	if got := status(tok); got != http.StatusServiceUnavailable {
		t.Fatalf("issuer unreachable, nothing cached: %d, want 503", got)
	}
	if reached.Load() != 0 {
		t.Fatal("a handler ran with no verification keys")
	}

	// The issuer comes up: the verifier recovers without being rebuilt.
	issuer.Start()
	deadline := time.Now().Add(10 * time.Second)
	for status(tok) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("verifier never fetched the keys after the issuer started")
		}
		time.Sleep(60 * time.Millisecond)
	}

	// The issuer dies and the cache goes stale: keys already known keep
	// working (documented), anything else stays refused.
	issuer.Kill()
	time.Sleep(120 * time.Millisecond) // older than MaxAge
	if got := status(tok); got != http.StatusOK {
		t.Fatalf("issuer down, cached key: %d, want 200 (cached keys keep working)", got)
	}
	reachedBefore := reached.Load()
	rotated := keySet(t, k2)
	if got := status(issue(rotated, "u2")); got == http.StatusOK {
		t.Fatal("a token of a key nobody has seen was accepted while the issuer was down")
	}
	// Same key id as the cached one, different key material.
	if got := status(issue(keySet(t, generateKey(t, "k1")), "mallory")); got == http.StatusOK {
		t.Fatal("a token signed with an unknown key under a known key id was accepted while the issuer was down")
	}
	if reached.Load() != reachedBefore {
		t.Fatal("a handler ran for a refused token")
	}

	// The issuer returns after a key rotation (new key first, old kept): the
	// new key is picked up, the old tokens still verify, no restart.
	issuer.keys.Store(keySet(t, k2, k1))
	issuer.Start()
	newTok := issue(rotated, "u2")
	deadline = time.Now().Add(10 * time.Second)
	for status(newTok) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("verifier never picked up the rotated key after the issuer returned")
		}
		time.Sleep(60 * time.Millisecond)
	}
	if got := status(tok); got != http.StatusOK {
		t.Fatalf("token of the old key after rotation: %d, want 200", got)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

type capture struct {
	mu    sync.Mutex
	codes map[string]string
}

func (c *capture) Send(_ context.Context, dest, code string, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.codes[dest] = code
	return nil
}

// code waits for the code sent to dest and takes it: the service sends after
// it has answered, so a code left here would be mistaken for the next one.
func (c *capture) code(t *testing.T, dest string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		v := c.codes[dest]
		delete(c.codes, dest)
		c.mu.Unlock()
		if v != "" {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no code sent to %s", dest)
	return ""
}

type harness struct {
	t   *testing.T
	srv *httptest.Server
	cap *capture
	a   *Auth
}

func newHarness(t *testing.T) *harness {
	return newHarnessEnv(t, map[string]string{"APP_ENV": "test"})
}

// newHarnessEnv starts an auth service configured by env.
func newHarnessEnv(t *testing.T, env map[string]string) *harness {
	return newHarnessStore(t, env, nil)
}

// newHarnessStore is newHarnessEnv on the key-value store st (nil: the dev
// stand-in), so a test can move its clock or make it fail.
func newHarnessStore(t *testing.T, env map[string]string, st kv.Store) *harness {
	t.Helper()
	s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if st != nil {
		s.KV = st
	}
	a, err := build(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &capture{codes: map[string]string{}}
	a.senders = map[string]Sender{ChannelEmail: c, ChannelPhone: c}
	a.routes(s)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &harness{t: t, srv: srv, cap: c, a: a}
}

func (h *harness) do(method, path, token string, body any, hdr ...string) (int, map[string]any) {
	h.t.Helper()
	var b bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&b).Encode(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, &b)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) login(channel, dest string) (access, refresh, userID string) {
	h.t.Helper()
	if code, _ := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": channel, "destination": dest}); code != 202 {
		h.t.Fatalf("request otp: %d", code)
	}
	norm, _ := normalize(channel, dest)
	code := h.cap.code(h.t, norm)
	h.cap.mu.Lock()
	delete(h.cap.codes, norm)
	h.cap.mu.Unlock()
	st, out := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": channel, "destination": dest, "code": code})
	if st != 200 {
		h.t.Fatalf("verify: %d %v", st, out)
	}
	return out["access_token"].(string), out["refresh_token"].(string), out["user"].(map[string]any)["id"].(string)
}

func TestFullSignInFlow(t *testing.T) {
	h := newHarness(t)

	// Wrong codes are rejected; after the limit the code is burned and the
	// address is locked out for a while.
	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": "Mallory@Example.com"})
	real := h.cap.code(t, "mallory@example.com")
	for i := 0; i < 5; i++ {
		if st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": "mallory@example.com", "code": "000000x"}); st != 401 {
			t.Fatalf("wrong code %d: %d", i, st)
		}
	}
	if st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": "mallory@example.com", "code": real}); st != 429 {
		t.Fatalf("after 5 wrong codes: %d, want 429 (locked out)", st)
	}

	access, refresh, uid := h.login("email", " Alice@Example.com ")
	st, me := h.do("GET", "/auth/me", access, nil)
	if st != 200 || me["email"] != "alice@example.com" || me["role"] != "user" {
		t.Fatalf("me: %d %v", st, me)
	}
	// Signing in again with the same address finds the same user.
	_, _, uid2 := h.login("email", "alice@example.com")
	if uid2 != uid {
		t.Fatal("second sign-in created a new user")
	}

	// Refresh rotates: the new pair works, the old refresh token is dead.
	st, out := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	if st != 200 {
		t.Fatalf("refresh: %d", st)
	}
	access2 := out["access_token"].(string)
	if st, _ := h.do("GET", "/auth/me", access2, nil); st != 200 {
		t.Fatalf("rotated access token: %d", st)
	}
	// Reusing the consumed token signals theft: the whole session dies,
	// including the tokens the legitimate refresh produced.
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh}); st != 401 {
		t.Fatalf("reused refresh token: %d, want 401", st)
	}
	if st, _ := h.do("GET", "/auth/me", access2, nil); st != 401 {
		t.Fatalf("session after refresh-token reuse: %d, want 401", st)
	}
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": out["refresh_token"].(string)}); st != 401 {
		t.Fatalf("refresh of the revoked session: %d, want 401", st)
	}

	// Logout kills the session: its access and refresh tokens stop working.
	access3, refresh3, _ := h.login("email", "alice@example.com")
	if st, _ := h.do("POST", "/auth/logout", access3, map[string]string{"refresh_token": refresh3}); st != 204 {
		t.Fatalf("logout: %d", st)
	}
	if st, _ := h.do("GET", "/auth/me", access3, nil); st != 401 {
		t.Fatalf("access after logout: %d", st)
	}
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh3}); st != 401 {
		t.Fatalf("refresh after logout: %d", st)
	}
	// Other sessions of the same user are untouched.
	other, _, _ := h.login("email", "alice@example.com")
	if st, _ := h.do("GET", "/auth/me", other, nil); st != 200 {
		t.Fatalf("other session: %d", st)
	}
}

func TestPhoneAndInternalRevoke(t *testing.T) {
	h := newHarness(t)
	access, refresh, uid := h.login("phone", "+20 100-123-4567")
	if st, u := h.do("GET", "/internal/users/"+uid, "", nil); st != 200 || u["phone"] != "+201001234567" {
		t.Fatalf("internal get: %d %v", st, u)
	}
	if st, _ := h.do("GET", "/internal/users/"+uid, "", nil); st != 200 {
		t.Fatalf("internal route without a certificate in dev: %d, want 200", st)
	}
	if st, _ := h.do("POST", "/internal/users/"+uid+"/revoke", "", nil); st != 204 {
		t.Fatalf("revoke: %d", st)
	}
	if st, _ := h.do("GET", "/auth/me", access, nil); st != 401 {
		t.Fatalf("access after revoke: %d", st)
	}
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh}); st != 401 {
		t.Fatalf("refresh after revoke: %d", st)
	}
	// Signing in again after the revocation works, including refresh.
	access, refresh, _ = h.login("phone", "+201001234567")
	if st, _ := h.do("GET", "/auth/me", access, nil); st != 200 {
		t.Fatalf("new login after revoke: %d", st)
	}
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh}); st != 200 {
		t.Fatalf("refresh of a post-revocation login: %d", st)
	}
}

func TestValidationAndRateLimit(t *testing.T) {
	h := newHarness(t)
	for _, bad := range []map[string]string{
		{"channel": "email", "destination": "not-an-email"},
		{"channel": "phone", "destination": "01001234567"},
		{"channel": "fax", "destination": "x"},
	} {
		if st, _ := h.do("POST", "/auth/otp/request", "", bad); st != 400 {
			t.Fatalf("%v: %d, want 400", bad, st)
		}
	}
	for i := 0; i < 5; i++ {
		if st, _ := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": "spam@example.com"}); st != 202 {
			t.Fatalf("request %d: %d", i, st)
		}
	}
	if st, _ := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": "spam@example.com"}); st != 429 {
		t.Fatalf("6th request for one address: %d, want 429", st)
	}
}

func TestProductionRefusesLogSenders(t *testing.T) {
	env := map[string]string{"APP_ENV": "local"}
	s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if _, err := build(s, nil); err != nil {
		t.Fatalf("dev with log senders: %v", err)
	}
	s.Config.Dev = false
	if _, err := build(s, nil); err == nil {
		t.Fatal("log senders must be refused outside dev")
	}
}

// A service that only verifies fetches the public keys from /internal/jwks
// and accepts auth's tokens; it holds no key that could mint one.
func TestTokensVerifyThroughJWKS(t *testing.T) {
	h := newHarness(t)
	access, _, userID := h.login("email", "jwks@example.com")

	rk, err := jwt.NewRemoteKeys(jwt.RemoteOptions{URL: h.srv.URL + "/internal/jwks"})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := jwt.New(jwt.Options{Keys: rk, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := verifier.Verify(context.Background(), access)
	if err != nil || c.UserID != userID {
		t.Fatalf("Verify through JWKS = %v, %v", c, err)
	}
	if _, err := verifier.Issue(jwt.Subject{UserID: "x"}); !errors.Is(err, jwt.ErrCannotSign) {
		t.Fatalf("a verifier must not be able to sign: %v", err)
	}
	// In dev (no TLS) internal routes let callers without a certificate through; the public route is always open.
	if st, _ := h.do("GET", "/internal/jwks", "", nil); st != http.StatusOK {
		t.Fatalf("/internal/jwks without a certificate in dev: %d, want 200", st)
	}
	if st, out := h.do("GET", "/auth/.well-known/jwks.json", "", nil); st != 200 || len(out["keys"].([]any)) != 1 {
		t.Fatalf("public JWKS: %d %v", st, out)
	}
}

func TestProductionNeedsSigningAndOTPKeys(t *testing.T) {
	env := map[string]string{"APP_ENV": "production"}
	s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err == nil {
		defer s.Shutdown(context.Background())
		_, err = build(s, nil)
	}
	if err == nil {
		t.Fatal("production without keys must fail")
	}
	// service.New already refuses production without mTLS; build is reached
	// only with it. Check the auth-specific messages through the env alone.
	e := config.FromMap(env)
	jwt.SigningKeysFromEnv(e, jwt.EnvOptions{})
	if e.Err() == nil || !strings.Contains(e.Err().Error(), "JWT_SIGNING_KEYS") {
		t.Fatalf("missing signing keys not reported: %v", e.Err())
	}
}

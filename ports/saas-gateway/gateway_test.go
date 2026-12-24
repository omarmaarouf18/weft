package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
)

const (
	adminTok    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	reviewerTok = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// seen is one request a fake backend received.
type seen struct {
	Method, Path, Query string
	Header              http.Header
	Body                []byte
}

// backend is a fake saas-core service that records what the gateway sent it.
type backend struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []seen
	// handler answers after the request is recorded; nil answers 200 {"ok":true}.
	handler http.HandlerFunc
}

func newBackend(t *testing.T) *backend {
	b := &backend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.reqs = append(b.reqs, seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
		h := b.handler
		b.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *backend) last(t *testing.T) seen {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.reqs) == 0 {
		t.Fatal("backend received no request")
	}
	return b.reqs[len(b.reqs)-1]
}

func (b *backend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.reqs)
}

// authBackend is a fake auth-service that also answers reviewer verification.
func authBackend(t *testing.T) *backend {
	b := newBackend(t)
	b.handler = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/reviewer/verify" || r.URL.Path == "/internal/reviewer/verify" {
			if r.Header.Get("X-Reviewer-Token") != reviewerTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "rev-1", "name": "Rana"})
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	return b
}

type env struct {
	t                         *testing.T
	srv                       *httptest.Server
	svc                       *service.Service
	auth, users, chat, notify *backend
}

// newEnv starts the gateway in dev (in-memory stores and limits) in front of
// four fake backends. vars adds or overrides environment variables.
func newEnv(t *testing.T, vars map[string]string) *env { return newEnvLimits(t, vars, nil) }

// newEnvLimits is newEnv with another limiter store (nil keeps the default).
func newEnvLimits(t *testing.T, vars map[string]string, limits ratelimit.Store) *env {
	t.Helper()
	e := &env{t: t, auth: authBackend(t), users: newBackend(t), chat: newBackend(t), notify: newBackend(t)}
	cfg := map[string]string{
		"APP_ENV": "test", "ADMIN_API_TOKEN": adminTok, "ALLOWED_ORIGIN": "https://app.example.com",
		"AUTH_SERVICE_URL": e.auth.URL, "USER_SERVICE_URL": e.users.URL, "CHAT_SERVICE_URL": e.chat.URL,
		"NOTIFICATION_SERVICE_URL": e.notify.URL,
	}
	for k, v := range vars {
		cfg[k] = v
	}
	s, err := service.New("api-gateway", append(serviceOptions(), service.WithGetenv(func(k string) string { return cfg[k] }),
		service.WithRegistry(obs.NewRegistry()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if limits != nil {
		s.Limits = limits
	}
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	e.svc = s
	e.srv = httptest.NewServer(s.Handler())
	t.Cleanup(e.srv.Close)
	return e
}

// do sends a request through the gateway. Headers are "Name: value" strings.
func (e *env) do(method, path string, body io.Reader, hdr ...string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, h := range hdr {
		k, v, _ := strings.Cut(h, ": ")
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func jsonOf(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %q", b)
	}
	return m
}

func TestRoutesStripPrefixAndKeepNamespace(t *testing.T) {
	e := newEnv(t, nil)
	for _, c := range []struct {
		path, upstreamPath, prefix string
		to                         *backend
	}{
		{"/api/v1/auth/login", "/auth/login", "/api/v1/auth/", e.auth},
		{"/api/v1/users/me", "/users/me", "/api/v1/users/", e.users},
		{"/api/v1/chat/tickets", "/chat/tickets", "/api/v1/chat/", e.chat},
		{"/api/v1/notifications/history", "/notifications/history", "/api/v1/notifications/", e.notify},
		// The bare collection path is proxied, not redirected.
		{"/api/v1/notifications", "/notifications", "/api/v1/notifications/", e.notify},
		{"/api/v1/auth", "/auth", "/api/v1/auth/", e.auth},
	} {
		resp, _ := e.do("DELETE", c.path+"?x=1&y=2", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", c.path, resp.StatusCode)
			continue
		}
		got := c.to.last(t)
		if got.Method != "DELETE" || got.Path != c.upstreamPath || got.Query != "x=1&y=2" {
			t.Errorf("%s reached backend as %s %s?%s, want DELETE %s?x=1&y=2", c.path, got.Method, got.Path, got.Query, c.upstreamPath)
		}
		if p := got.Header.Get("X-Forwarded-Prefix"); p != c.prefix {
			t.Errorf("%s: X-Forwarded-Prefix = %q, want %q", c.path, p, c.prefix)
		}
	}
	// Nothing outside the four routes is proxied.
	resp, _ := e.do("GET", "/api/v1/billing/x", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unrouted path: %d, want 404", resp.StatusCode)
	}
}

func TestProxyHeaders(t *testing.T) {
	e := newEnv(t, nil)
	e.do("GET", "/api/v1/users/me", nil,
		"X-Internal-Token: forged", "X-Gateway-Secret: forged", "X-Real-IP: 6.6.6.6", "X-Forwarded-For: 203.0.113.9, 10.0.0.1",
		"Authorization: Bearer abc", "X-Request-ID: req-123")
	got := e.users.last(t)
	for _, h := range []string{"X-Internal-Token", "X-Gateway-Secret"} {
		if v := got.Header.Get(h); v != "" {
			t.Errorf("%s reached the backend: %q", h, v)
		}
	}
	// The test client connects from loopback, which is a trusted proxy by default.
	if got.Header.Get("X-Forwarded-For") != "203.0.113.9" || got.Header.Get("X-Real-IP") != "203.0.113.9" {
		t.Errorf("client address: XFF %q, X-Real-IP %q", got.Header.Get("X-Forwarded-For"), got.Header.Get("X-Real-IP"))
	}
	if got.Header.Get("Authorization") != "Bearer abc" {
		t.Error("Authorization was not forwarded")
	}
	if got.Header.Get("X-Request-ID") != "req-123" {
		t.Errorf("X-Request-ID = %q", got.Header.Get("X-Request-ID"))
	}
}

func TestUntrustedPeerCannotForgeClientAddress(t *testing.T) {
	// Only 10.0.0.0/8 is a trusted proxy; the test client is 127.0.0.1.
	e := newEnv(t, map[string]string{"TRUSTED_PROXY_IPS": "10.0.0.0/8"})
	e.do("GET", "/api/v1/users/me", nil, "X-Forwarded-For: 203.0.113.9", "X-Real-IP: 6.6.6.6")
	got := e.users.last(t)
	if got.Header.Get("X-Forwarded-For") != "127.0.0.1" || got.Header.Get("X-Real-IP") != "127.0.0.1" {
		t.Errorf("forged address passed: XFF %q, X-Real-IP %q", got.Header.Get("X-Forwarded-For"), got.Header.Get("X-Real-IP"))
	}
}

func TestLegacyGatewaySecretShim(t *testing.T) {
	// Off by default: no secret is invented.
	e := newEnv(t, nil)
	e.do("GET", "/api/v1/chat/x", nil)
	if v := e.chat.last(t).Header.Get("X-Gateway-Secret"); v != "" {
		t.Errorf("X-Gateway-Secret = %q without LEGACY_GATEWAY_SECRET", v)
	}
	// On: the configured value replaces whatever the client sent.
	e = newEnv(t, map[string]string{"LEGACY_GATEWAY_SECRET": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"})
	e.do("GET", "/api/v1/chat/x", nil, "X-Gateway-Secret: forged")
	if v := e.chat.last(t).Header.Get("X-Gateway-Secret"); v != "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
		t.Errorf("X-Gateway-Secret = %q", v)
	}
}

func TestPathGuard(t *testing.T) {
	e := newEnv(t, nil)
	for _, p := range []string{"/api/v1/chat/a%2F..%2Fb", "/api/v1/chat/a%5Cb", "/api/v1/chat/a%2fb"} {
		resp, _ := e.do("GET", p, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, resp.StatusCode)
		}
	}
	if e.chat.count() != 0 {
		t.Error("a guarded path reached the backend")
	}
}

func TestUpstreamDownAnswers502(t *testing.T) {
	e := newEnv(t, nil)
	e.chat.Close()
	resp, body := e.do("GET", "/api/v1/chat/x", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", resp.StatusCode)
	}
	m := jsonOf(t, body)
	if m["error"] != "service unavailable" || m["target"] != "/api/v1/chat/" {
		t.Errorf("body = %s", body)
	}
	if strings.Contains(string(body), "dial") || strings.Contains(string(body), "127.0.0.1") {
		t.Errorf("body leaks the upstream address: %s", body)
	}
}

func TestUpstream5xxPassesThrough(t *testing.T) {
	e := newEnv(t, nil)
	e.users.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"photo_storage_unavailable"}`))
	}
	resp, body := e.do("POST", "/api/v1/users/photo", strings.NewReader("x"))
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "photo_storage_unavailable") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
}

func TestGETIsRetriedUntilTheBackendAnswers(t *testing.T) {
	e := newEnv(t, nil)
	var n int
	e.users.handler = func(w http.ResponseWriter, r *http.Request) {
		n++ // serialised by the test: one request at a time
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	resp, body := e.do("GET", "/api/v1/users/services", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("got %d %s, want the third attempt's 200", resp.StatusCode, body)
	}
	if got := e.users.count(); got != 3 {
		t.Fatalf("backend saw %d requests, want 3 (1 + 2 retries)", got)
	}
}

func TestFinalUpstream5xxOfARetriedGETPassesThrough(t *testing.T) {
	e := newEnv(t, nil)
	e.users.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "users")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"photo_storage_unavailable"}`))
	}
	resp, body := e.do("GET", "/api/v1/users/services/photo", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Backend") != "users" || !strings.Contains(string(body), "photo_storage_unavailable") {
		t.Fatalf("got %d %v %s, want the backend's answer unchanged", resp.StatusCode, resp.Header, body)
	}
	if got := e.users.count(); got != 3 {
		t.Fatalf("backend saw %d requests, want 3", got)
	}
}

func TestPOSTIsNeverRetried(t *testing.T) {
	e := newEnv(t, nil)
	e.users.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	resp, _ := e.do("POST", "/api/v1/users/jobs/track", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := e.users.count(); got != 1 {
		t.Fatalf("backend saw %d requests, want exactly 1", got)
	}
}

func TestCircuitBreakerShedsALoadFailingRoute(t *testing.T) {
	e := newEnv(t, nil)
	e.users.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	for i := 0; i < 5; i++ {
		if resp, _ := e.do("POST", "/api/v1/users/jobs/track", strings.NewReader(`{}`)); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("call %d: status %d", i, resp.StatusCode)
		}
	}
	reached := e.users.count()
	resp, body := e.do("POST", "/api/v1/users/jobs/track", strings.NewReader(`{}`))
	m := jsonOf(t, body)
	if resp.StatusCode != http.StatusBadGateway || m["error"] != "service unavailable" || m["target"] != "/api/v1/users/" {
		t.Fatalf("open breaker: %d %s, want the gateway's own 502", resp.StatusCode, body)
	}
	if e.users.count() != reached {
		t.Fatal("an open breaker must not reach the backend")
	}
	// Another route is not affected.
	if resp, _ := e.do("GET", "/api/v1/chat/x", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("chat route: %d, want 200", resp.StatusCode)
	}
	// /health/internal says which breaker is open.
	_, hb := e.do("GET", "/health/internal", nil)
	var health struct {
		Dependencies []struct{ Name, State string } `json:"dependencies"`
	}
	if err := json.Unmarshal(hb, &health); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, d := range health.Dependencies {
		states[d.Name] = d.State
	}
	if len(states) != 4 || states["/api/v1/users/"] != "open" || states["/api/v1/chat/"] != "closed" {
		t.Fatalf("dependencies = %v, want four routes with only users open", states)
	}
}

func TestStreamIsNotBuffered(t *testing.T) {
	e := newEnv(t, nil)
	release := make(chan struct{})
	e.notify.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: connected\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-release
	}
	defer close(release)
	resp, err := http.Get(e.srv.URL + "/api/v1/notifications/stream?token=x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- l
	}()
	select {
	case l := <-line:
		if l != "event: connected\n" {
			t.Errorf("first line = %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first event did not arrive while the stream is open: the response is buffered")
	}
}

func TestCORS(t *testing.T) {
	e := newEnv(t, nil)
	// Preflight from an allowed origin: answered by the gateway, never proxied.
	resp, _ := e.do("OPTIONS", "/api/v1/auth/login", nil, "Origin: https://app.example.com", "Access-Control-Request-Method: POST")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed preflight: %d", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || resp.Header.Get("Vary") != "Origin" {
		t.Errorf("origin headers: %v", resp.Header)
	}
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		if !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), m) {
			t.Errorf("method %s not allowed in %q", m, resp.Header.Get("Access-Control-Allow-Methods"))
		}
	}
	for _, h := range []string{"Authorization", "Content-Type", "X-Reviewer-Token", "X-App-Version"} {
		if !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), h) {
			t.Errorf("header %s not allowed in %q", h, resp.Header.Get("Access-Control-Allow-Headers"))
		}
	}
	for _, h := range []string{"X-Internal-Token", "X-Forwarded-For"} {
		if strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), h) {
			t.Errorf("browsers must not be allowed to send %s", h)
		}
	}
	if e.auth.count() != 0 {
		t.Error("a preflight reached the backend")
	}
	// Preflight from another origin.
	resp, _ = e.do("OPTIONS", "/api/v1/auth/login", nil, "Origin: https://evil.example")
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("disallowed preflight: %d %v", resp.StatusCode, resp.Header)
	}
	// Actual requests: the allowed origin is echoed, another one is not (and is not blocked server-side).
	resp, _ = e.do("GET", "/api/v1/auth/x", nil, "Origin: https://app.example.com")
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Errorf("allowed origin not echoed: %v", resp.Header)
	}
	resp, _ = e.do("GET", "/api/v1/auth/x", nil, "Origin: https://evil.example")
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("disallowed origin echoed: %v", resp.Header)
	}
}

func TestWildcardOriginIsDevOnly(t *testing.T) {
	e := newEnv(t, map[string]string{"ALLOWED_ORIGIN": "*"})
	resp, _ := e.do("OPTIONS", "/api/v1/auth/login", nil, "Origin: https://anything.example")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("dev wildcard: %d %v", resp.StatusCode, resp.Header)
	}
	for dev, wantErr := range map[bool]bool{true: false, false: true} {
		env := newConfigEnv(map[string]string{"ALLOWED_ORIGIN": "*"})
		loadOrigins(env, dev)
		if got := env.Err() != nil; got != wantErr {
			t.Errorf("dev=%v: error = %v, want %v", dev, env.Err(), wantErr)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t, nil)
	big := bytes.Repeat([]byte("x"), 2<<20)
	// 2 MiB to an ordinary route: refused, never fully delivered.
	resp, _ := e.do("POST", "/api/v1/users/profile", bytes.NewReader(big))
	if resp.StatusCode == http.StatusOK {
		t.Error("a 2 MiB body was accepted on an ordinary route")
	}
	if n := e.users.count(); n > 0 && len(e.users.last(t).Body) == len(big) {
		t.Error("the whole 2 MiB body reached the backend")
	}
	// The same body on an upload path is allowed (10 MiB).
	for _, p := range []string{"/api/v1/chat/tickets/1/attachment", "/api/v1/users/photo", "/api/v1/users/documents/kyc", "/api/v1/chat/upload"} {
		resp, _ = e.do("POST", p, bytes.NewReader(big))
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d, want the upload to pass", p, resp.StatusCode)
		}
	}
	// And a body over 10 MiB is refused everywhere.
	resp, _ = e.do("POST", "/api/v1/users/photo", bytes.NewReader(bytes.Repeat([]byte("x"), 11<<20)))
	if resp.StatusCode == http.StatusOK {
		t.Error("an 11 MiB body was accepted")
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t, nil)
	from := func(ip, path string) (*http.Response, []byte) { return e.do("GET", path, nil, "X-Forwarded-For: "+ip) }

	for i := 0; i < 300; i++ {
		if resp, _ := from("203.0.113.1", "/health"); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: %d", i+1, resp.StatusCode)
		}
	}
	resp, body := from("203.0.113.1", "/health")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("request 301: %d, want 429", resp.StatusCode)
	}
	if !strings.HasPrefix(string(body), `{"error":"too many requests, locked out for `) || resp.Header.Get("Retry-After") == "" {
		t.Errorf("429 body %q, Retry-After %q", body, resp.Header.Get("Retry-After"))
	}
	// Another client is unaffected.
	if resp, _ := from("203.0.113.2", "/health"); resp.StatusCode != http.StatusOK {
		t.Errorf("another client: %d", resp.StatusCode)
	}
	// The stream has its own bucket: the locked-out client can still connect.
	e.notify.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	if resp, _ := from("203.0.113.1", "/api/v1/notifications/stream"); resp.StatusCode != http.StatusOK {
		t.Errorf("stream while the general bucket is exhausted: %d", resp.StatusCode)
	}
	// Loopback (probes) is never limited.
	for i := 0; i < 310; i++ {
		if resp, _ := e.do("GET", "/health", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("loopback request %d: %d", i+1, resp.StatusCode)
		}
	}
}

// downLimits is a limiter store that cannot be reached.
type downLimits struct{ ratelimit.Store }

func (downLimits) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("dial tcp 10.0.0.7:6379: connection refused")
}

// An outage of the limiter store denies every client, but as an outage (503)
// and not as if the client had sent too much (429).
func TestRateLimiterOutageAnswers503(t *testing.T) {
	e := newEnvLimits(t, nil, downLimits{})
	for _, path := range []string{"/health", "/api/v1/users/profile", "/api/v1/notifications/stream"} {
		resp, body := e.do("GET", path, nil, "X-Forwarded-For: 203.0.113.1")
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" || jsonOf(t, body)["code"] != "service_unavailable" {
			t.Errorf("%s: %d, Retry-After %q, %s; want 503", path, resp.StatusCode, resp.Header.Get("Retry-After"), body)
		}
		if strings.Contains(string(body), "10.0.0.7") {
			t.Errorf("%s: the answer leaks the cause: %s", path, body)
		}
	}
	if n := e.users.count() + e.notify.count(); n != 0 {
		t.Errorf("%d requests passed a limiter that is down", n)
	}
	// Probes from loopback do not ask the limiter.
	if resp, _ := e.do("GET", "/health", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("loopback probe: %d", resp.StatusCode)
	}
}

func TestStreamBucketLimits100(t *testing.T) {
	e := newEnv(t, nil)
	e.notify.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	for i := 0; i < 100; i++ {
		if resp, _ := e.do("GET", "/api/v1/notifications/stream", nil, "X-Forwarded-For: 198.51.100.7"); resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: %d", i+1, resp.StatusCode)
		}
	}
	if resp, _ := e.do("GET", "/api/v1/notifications/stream", nil, "X-Forwarded-For: 198.51.100.7"); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("stream 101: %d, want 429", resp.StatusCode)
	}
	// The general bucket is untouched by stream connects.
	if resp, _ := e.do("GET", "/health", nil, "X-Forwarded-For: 198.51.100.7"); resp.StatusCode != http.StatusOK {
		t.Errorf("general request after stream limit: %d", resp.StatusCode)
	}
}

func TestOwnEndpoints(t *testing.T) {
	e := newEnv(t, nil)
	resp, body := e.do("GET", "/health", nil)
	if resp.StatusCode != 200 || jsonOf(t, body)["status"] != "ok" {
		t.Errorf("/health: %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.do("POST", "/health", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /health: %d", resp.StatusCode)
	}
	resp, body = e.do("GET", "/", nil)
	if m := jsonOf(t, body); resp.StatusCode != 200 || m["service"] != "api-gateway" || m["version"] != "0.1.0" {
		t.Errorf("/: %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.do("POST", "/", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d", resp.StatusCode)
	}
	if resp, _ := e.do("GET", "/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/nope: %d", resp.StatusCode)
	}
	// The kit's own probe stays available.
	if resp, _ := e.do("GET", "/healthz", nil); resp.StatusCode != 200 {
		t.Errorf("/healthz: %d", resp.StatusCode)
	}
	// An internet-facing listener serves neither readiness details nor metrics.
	for _, p := range []string{"/readyz", "/metrics"} {
		if resp, _ := e.do("GET", p, nil); resp.StatusCode == 200 {
			t.Errorf("%s is served on the public listener", p)
		}
	}
}

func putPolicy(e *env, body string) (*http.Response, map[string]any) {
	resp, b := e.do("PUT", "/api/v1/admin/version-config", strings.NewReader(body), "X-Admin-Token: "+adminTok, "Content-Type: application/json")
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return resp, m
}

func TestVersionConfigAdmin(t *testing.T) {
	e := newEnv(t, nil)
	// The operator credential is required; the internal token never works here.
	for _, hdr := range [][]string{nil, {"X-Admin-Token: wrong"}, {"X-Internal-Token: " + adminTok}} {
		if resp, _ := e.do("GET", "/api/v1/admin/version-config", nil, hdr...); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%v: %d, want 403", hdr, resp.StatusCode)
		}
	}
	resp, body := e.do("GET", "/api/v1/admin/version-config", nil, "X-Admin-Token: "+adminTok)
	if m := jsonOf(t, body); resp.StatusCode != 200 || m["id"] != "global" || m["enforce_minimum_version"] != false {
		t.Fatalf("GET: %d %s", resp.StatusCode, body)
	}
	resp, m := putPolicy(e, `{"latest_version":"2.1.0","minimum_supported_version":"2.0.0","enforce_minimum_version":true,"download_url":"https://github.com/o/r/releases/latest/download/app.apk"}`)
	cfg, _ := m["config"].(map[string]any)
	if resp.StatusCode != 200 || cfg["latest_version"] != "2.1.0" || cfg["revision"] != float64(1) || m["message"] != "version configuration updated successfully" {
		t.Fatalf("PUT: %d %v", resp.StatusCode, m)
	}
	_, m = putPolicy(e, `{"latest_version":"2.2.0","minimum_supported_version":"2.0.0","download_url":"https://play.google.com/store/apps/details?id=x"}`)
	if cfg, _ := m["config"].(map[string]any); cfg["revision"] != float64(2) {
		t.Errorf("revision after the second update: %v", m)
	}
	for name, body := range map[string]string{
		"bad json":    `{`,
		"bad latest":  `{"latest_version":"x","minimum_supported_version":"1.0.0","download_url":"https://github.com/a"}`,
		"bad minimum": `{"latest_version":"1.0.0","minimum_supported_version":"1.0","download_url":"https://github.com/a"}`,
		"http url":    `{"latest_version":"1.0.0","minimum_supported_version":"1.0.0","download_url":"http://github.com/a"}`,
		"other host":  `{"latest_version":"1.0.0","minimum_supported_version":"1.0.0","download_url":"https://evil.example/app.apk"}`,
	} {
		if resp, _ := putPolicy(e, body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, resp.StatusCode)
		}
	}
	if resp, _ := e.do("POST", "/api/v1/admin/version-config", nil, "X-Admin-Token: "+adminTok); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", resp.StatusCode)
	}
}

func TestVersionGate(t *testing.T) {
	e := newEnv(t, nil)
	get := func(hdr ...string) (*http.Response, map[string]any) {
		resp, b := e.do("GET", "/api/v1/users/me", nil, hdr...)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		return resp, m
	}
	// Enforcement off: everything passes, whatever the header says.
	for _, v := range []string{"", "0.0.1", "garbage"} {
		var hdr []string
		if v != "" {
			hdr = []string{"X-App-Version: " + v}
		}
		if resp, _ := get(hdr...); resp.StatusCode != 200 {
			t.Errorf("enforcement off, version %q: %d", v, resp.StatusCode)
		}
	}
	if resp, _ := putPolicy(e, `{"latest_version":"2.1.0","minimum_supported_version":"2.0.0","enforce_minimum_version":true,"download_url":"https://github.com/o/r/app.apk"}`); resp.StatusCode != 200 {
		t.Fatal("policy not saved")
	}
	check := func(name string, hdr []string, wantStatus int, wantMessage string) {
		t.Helper()
		resp, m := get(hdr...)
		if resp.StatusCode != wantStatus {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, wantStatus)
			return
		}
		if wantStatus != http.StatusUpgradeRequired {
			return
		}
		if m["error"] != "app_update_required" || m["message"] != wantMessage || m["minimum_version"] != "2.0.0" ||
			m["latest_version"] != "2.1.0" || m["download_url"] != "https://github.com/o/r/app.apk" {
			t.Errorf("%s: body %v", name, m)
		}
	}
	check("missing header", nil, 426, "X-App-Version header is required")
	check("invalid header", []string{"X-App-Version: banana"}, 426, "Invalid X-App-Version header format")
	check("below minimum", []string{"X-App-Version: 1.9.9"}, 426, "A required app update is available. Please update to continue using Waddify.")
	check("at minimum", []string{"X-App-Version: 2.0.0"}, 200, "")
	check("above minimum", []string{"X-App-Version: v2.5.0"}, 200, "")
	if _, m := get("X-App-Version: 1.9.9"); m["current_version"] != "1.9.9" {
		t.Errorf("current_version = %v", m["current_version"])
	}
	// Probes, the service info and the gateway's own admin routes are never gated.
	for _, p := range []string{"/health", "/", "/api/v1/admin/version-config"} {
		hdr := []string{"X-Admin-Token: " + adminTok}
		if resp, _ := e.do("GET", p, nil, hdr...); resp.StatusCode != 200 {
			t.Errorf("%s while enforcing: %d", p, resp.StatusCode)
		}
	}
	// So the reviewer console can still turn enforcement off.
	if resp, _ := e.do("GET", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok); resp.StatusCode != 200 {
		t.Errorf("/admin/version while enforcing: %d", resp.StatusCode)
	}
	// Preflights are answered before the gate.
	if resp, _ := e.do("OPTIONS", "/api/v1/users/me", nil, "Origin: https://app.example.com"); resp.StatusCode != 200 {
		t.Errorf("preflight while enforcing: %d", resp.StatusCode)
	}
	// The gate refused before proxying.
	before := e.users.count()
	get("X-App-Version: 1.0.0")
	if e.users.count() != before {
		t.Error("a refused request reached the backend")
	}
}

func reviewerPut(e *env, body string, hdr ...string) (*http.Response, map[string]any) {
	hdr = append([]string{"X-Reviewer-Token: " + reviewerTok, "Content-Type: application/json"}, hdr...)
	resp, b := e.do("PUT", "/admin/version", strings.NewReader(body), hdr...)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return resp, m
}

func TestReviewerVersion(t *testing.T) {
	e := newEnv(t, nil)
	if resp, _ := e.do("GET", "/admin/version", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no reviewer token: %d", resp.StatusCode)
	}
	if resp, _ := e.do("GET", "/admin/version", nil, "X-Reviewer-Token: nope"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad reviewer token: %d", resp.StatusCode)
	}
	resp, body := e.do("GET", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok, "X-Console-Client-IP: 198.51.100.20", "X-Forwarded-For: 6.6.6.6")
	if resp.StatusCode != 200 || jsonOf(t, body)["id"] != "global" {
		t.Fatalf("GET: %d %s", resp.StatusCode, body)
	}
	// The reviewer's address, not a forwarded one, goes to auth-service.
	v := e.auth.last(t)
	if v.Path != "/internal/reviewer/verify" || v.Header.Get("X-Console-Client-IP") != "198.51.100.20" || v.Header.Get("X-Reviewer-Token") != reviewerTok {
		t.Errorf("verification request: %s %v", v.Path, v.Header)
	}
	if v.Header.Get("X-Internal-Token") != "" || v.Header.Get("X-Forwarded-For") != "" {
		t.Errorf("verification carries %v", v.Header)
	}
	if resp, _ := e.do("DELETE", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: %d", resp.StatusCode)
	}

	// Writes need a reason.
	for _, body := range []string{`{"latest_version":"2.0.0"}`, `{"latest_version":"2.0.0","reason":"   "}`, `{"reason":"` + strings.Repeat("x", 1001) + `"}`} {
		if resp, _ := reviewerPut(e, body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%.40s: %d, want 400", body, resp.StatusCode)
		}
	}
	if resp, _ := reviewerPut(e, `{`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad json: %d", resp.StatusCode)
	}
	if resp, _ := reviewerPut(e, `{"reason":"x","download_url":"https://evil.example/a.apk"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("download host: %d", resp.StatusCode)
	}
	// A partial update keeps the other fields; POST is accepted like PUT.
	resp, m := reviewerPut(e, `{"latest_version":"3.0.0","enforce_minimum_version":true,"reason":"ship 3.0"}`, "X-Request-ID: req-77")
	cfg, _ := m["config"].(map[string]any)
	if resp.StatusCode != 200 || cfg["latest_version"] != "3.0.0" || cfg["minimum_supported_version"] != "1.0.0" || cfg["enforce_minimum_version"] != true {
		t.Fatalf("partial update: %d %v", resp.StatusCode, m)
	}
	resp, _ = e.do("POST", "/admin/version", strings.NewReader(`{"minimum_supported_version":"2.0.0","reason":"raise the floor"}`), "X-Reviewer-Token: "+reviewerTok)
	if resp.StatusCode != 200 {
		t.Errorf("POST: %d", resp.StatusCode)
	}

	// Both updates are in the audit trail, newest first.
	resp, body = e.do("GET", "/admin/internal/audit?action=version.update", nil)
	m = jsonOf(t, body)
	entries, _ := m["entries"].([]any)
	if resp.StatusCode != 200 || len(entries) != 2 || m["total"] != float64(2) {
		t.Fatalf("audit: %d %s", resp.StatusCode, body)
	}
	last, _ := entries[1].(map[string]any) // the first update
	if last["actor_id"] != "rev-1" || last["source"] != "api-gateway" || last["target_type"] != "version_policy" ||
		last["target_id"] != "global" || last["reason"] != "ship 3.0" || last["request_id"] != "req-77" ||
		!strings.Contains(fmt.Sprint(last["details"]), "latest=3.0.0") {
		t.Errorf("audit record: %v", last)
	}
	if e.auth.count() == 0 {
		t.Fatal("auth-service was never asked")
	}
}

func TestReviewerVerificationFailures(t *testing.T) {
	e := newEnv(t, nil)
	for name, c := range map[string]struct {
		auth func(w http.ResponseWriter, r *http.Request)
		want int
	}{
		"rate limited": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
		}, 429},
		"auth 500":       {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, 503},
		"auth forbids":   {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }, 401},
		"empty identity": {func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }, 500},
	} {
		e.auth.mu.Lock()
		e.auth.handler = c.auth
		e.auth.mu.Unlock()
		resp, _ := e.do("GET", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok)
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, c.want)
		}
		if name == "rate limited" && resp.Header.Get("Retry-After") != "42" {
			t.Errorf("Retry-After = %q", resp.Header.Get("Retry-After"))
		}
	}
	e.auth.Close()
	if resp, _ := e.do("GET", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("auth-service down: %d", resp.StatusCode)
	}
}

func TestLegacyInternalTokenShim(t *testing.T) {
	const tok = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	e := newEnv(t, map[string]string{"LEGACY_INTERNAL_TOKEN": tok})
	e.do("GET", "/admin/version", nil, "X-Reviewer-Token: "+reviewerTok)
	last := e.auth.last(t)
	if v := last.Header.Get("X-Internal-Token"); v != tok {
		t.Errorf("X-Internal-Token = %q", v)
	}
	// The original auth-service has no /internal/reviewer/verify.
	if last.Path != "/auth/reviewer/verify" {
		t.Errorf("verification path = %q, want /auth/reviewer/verify while the legacy token is set", last.Path)
	}
}

func TestAuditList(t *testing.T) {
	e := newEnv(t, nil)
	reviewerPut(e, `{"latest_version":"1.1.0","reason":"one"}`)
	reviewerPut(e, `{"latest_version":"1.2.0","reason":"two"}`)
	now := time.Now().UTC()
	for q, want := range map[string]int{
		"": 2, "?limit=1": 1, "?actor_id=rev-1": 2, "?actor_id=other": 0, "?action=version.update": 2, "?action=x": 0,
		"?target_id=global": 2, "?from=" + now.Add(-time.Minute).Format(time.RFC3339Nano): 2,
		"?from=" + now.Add(time.Minute).Format(time.RFC3339Nano): 0, "?to=" + now.Add(-time.Minute).Format(time.RFC3339Nano): 0,
	} {
		resp, body := e.do("GET", "/admin/internal/audit"+q, nil)
		m := jsonOf(t, body)
		entries, _ := m["entries"].([]any)
		if resp.StatusCode != 200 || len(entries) != want {
			t.Errorf("%q: %d, %d entries, want %d (%s)", q, resp.StatusCode, len(entries), want, body)
		}
	}
	if _, body := e.do("GET", "/admin/internal/audit?limit=1", nil); jsonOf(t, body)["total"] != float64(2) {
		t.Errorf("total ignores the limit: %s", body)
	}
	for _, q := range []string{"?limit=0", "?limit=1001", "?limit=x", "?from=yesterday", "?to=x"} {
		if resp, _ := e.do("GET", "/admin/internal/audit"+q, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", q, resp.StatusCode)
		}
	}
	if resp, _ := e.do("POST", "/admin/internal/audit", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", resp.StatusCode)
	}
}

// TestCallerCertificates pins who may call the gateway's own internal routes:
// each accepts only its saas-core callers' certificates, and a request without
// a certificate is refused outside dev.
func TestCallerCertificates(t *testing.T) {
	e := newEnv(t, map[string]string{"GATEWAY_IDENTITY": "api-gateway"})
	call := func(method, path, caller string, dev bool) int {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-Reviewer-Token", reviewerTok)
		if caller != "" {
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{caller}}}}}
		}
		w := httptest.NewRecorder()
		e.srv.Config.Handler.ServeHTTP(w, r)
		return w.Code
	}
	callers := []string{"api-gateway", "reviewer-console", "auth-service", "user-service", "chat-service"}
	routes := []struct {
		path    string
		allowed []string
	}{
		{"/health/internal", []string{"reviewer-console", "auth-service", "user-service", "chat-service"}},
		{"/admin/version", []string{"reviewer-console"}},
		{"/admin/internal/audit", []string{"auth-service"}},
	}
	for _, rt := range routes {
		for _, caller := range callers {
			got := call("GET", rt.path, caller, true)
			allowed := false
			for _, a := range rt.allowed {
				allowed = allowed || a == caller
			}
			switch {
			case allowed && got == http.StatusForbidden:
				t.Errorf("%s from %s: 403, want it let through", rt.path, caller)
			case !allowed && got != http.StatusForbidden:
				t.Errorf("%s from %s: %d, want 403", rt.path, caller, got)
			}
		}
	}
	resp, body := e.do("GET", "/health/internal", nil)
	if m := jsonOf(t, body); resp.StatusCode != 200 || m["status"] != "ok" || m["dependencies"] == nil {
		t.Errorf("/health/internal: %d %s", resp.StatusCode, body)
	}
}

func TestLoadRoutes(t *testing.T) {
	routes := func(vars map[string]string, dev bool) ([]Route, error) {
		env := newConfigEnv(vars)
		r := loadRoutes(env, dev)
		return r, env.Err()
	}
	// Defaults are saas-core's.
	r, err := routes(nil, false)
	if err != nil || len(r) != 4 || r[0].Target.String() != "https://auth-service:3002" || r[3].Target.String() != "https://notification-service:3004" {
		t.Fatalf("defaults: %v %v", r, err)
	}
	if _, err := routes(map[string]string{"CHAT_SERVICE_URL": "http://chat-service:3001"}, false); err == nil {
		t.Error("http target accepted outside dev")
	}
	if _, err := routes(map[string]string{"CHAT_SERVICE_URL": "http://chat-service:3001"}, true); err != nil {
		t.Errorf("http target refused in dev: %v", err)
	}
	for _, bad := range []string{"not a url", "ftp://x", "https://"} {
		if _, err := routes(map[string]string{"USER_SERVICE_URL": bad}, true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestStartupConfigErrors(t *testing.T) {
	try := func(vars map[string]string) error {
		cfg := map[string]string{"APP_ENV": "test", "ADMIN_API_TOKEN": adminTok}
		for k, v := range vars {
			cfg[k] = v
		}
		s, err := service.New("api-gateway", append(serviceOptions(), service.WithGetenv(func(k string) string { return cfg[k] }),
			service.WithRegistry(obs.NewRegistry()))...)
		if err != nil {
			return err
		}
		defer s.Shutdown(context.Background())
		return setup(s, nil)
	}
	// preflight is what -check-env runs: it reads the gateway's own variables
	// without connecting to anything.
	preflight := func(vars map[string]string) error {
		cfg := map[string]string{"APP_ENV": "test", "ADMIN_API_TOKEN": adminTok}
		for k, v := range vars {
			cfg[k] = v
		}
		_, err := service.New("api-gateway", append(serviceOptions(), service.WithGetenv(func(k string) string { return cfg[k] }),
			service.WithRegistry(obs.NewRegistry()))...)
		return err
	}
	if err := try(nil); err != nil {
		t.Fatalf("minimal config: %v", err)
	}
	for name, vars := range map[string]map[string]string{
		"no admin token":        {"ADMIN_API_TOKEN": ""},
		"bad trusted proxy":     {"TRUSTED_PROXY_IPS": "127.0.0.1,nope"},
		"bad trusted CIDR":      {"TRUSTED_PROXY_IPS": "10.0.0.0/99"},
		"bad version cache ttl": {"VERSION_CACHE_TTL": "soon"},
	} {
		if err := try(vars); err == nil {
			t.Errorf("%s: started", name)
		}
		if err := preflight(vars); err == nil {
			t.Errorf("%s: -check-env would not report it", name)
		}
	}
	// The removed shared secrets stop the gateway, like every kit service.
	for _, v := range []string{"GATEWAY_SECRET", "INTERNAL_SERVICE_TOKEN", "JWT_SECRET"} {
		if err := try(map[string]string{v: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}); err == nil {
			t.Errorf("%s accepted", v)
		}
	}
}

// The proxy variables are read once per process, so the test checks the
// setting itself rather than a lookup.
func TestTransportIgnoresProxyEnvironment(t *testing.T) {
	if tr := internalTransport(&tls.Config{MinVersion: tls.VersionTLS12}); tr.Proxy != nil {
		t.Error("the gateway would send internal traffic through an HTTP(S)_PROXY found in its environment")
	}
}

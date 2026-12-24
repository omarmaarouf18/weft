package main

// Hostile-request tests for the gateway's boundary (issue #45). The
// guarantee tests in contract_test.go use net/http's client, which cleans
// and re-encodes what it sends; these write raw bytes on a TCP connection so
// the gateway sees exactly what an attacker would send, and they record
// every request the upstream receives to prove nothing slipped through.

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/ws"
)

// newLiveRig is newRig on the service's real listener (s.Start), so the
// production server limits (header size, timeouts) apply.
func newLiveRig(t *testing.T, env map[string]string, up http.Handler) string {
	t.Helper()
	backend := httptest.NewServer(up)
	t.Cleanup(backend.Close)
	e := map[string]string{"APP_ENV": "test", "PORT": "0", "ADMIN_PORT": "0", "ROUTES": "/orders/=" + backend.URL, "RATE_LIMIT_PER_MIN": "1000"}
	for k, v := range env {
		e[k] = v
	}
	s, err := service.New("gateway", service.WithGetenv(func(k string) string { return e[k] }), service.PublicListener(), service.WithLargeBodies("/"), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := setup(s); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(s.Addr())
	return "http://127.0.0.1:" + port
}

// recorder is an upstream that keeps every request it saw.
type recorder struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body) // trailers arrive after the body
	c := r.Clone(r.Context())
	c.Trailer = r.Trailer.Clone()
	rec.mu.Lock()
	rec.reqs = append(rec.reqs, c)
	rec.mu.Unlock()
	_, _ = io.WriteString(w, "upstream")
}

func (rec *recorder) all() []*http.Request {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]*http.Request(nil), rec.reqs...)
}

// reachesInternal reports whether a path the upstream received could be
// read as an /internal/ route by any common normalisation: percent-decoding
// (twice), backslashes as slashes, dot segments, case.
func reachesInternal(raw string) bool {
	p := raw
	for i := 0; i < 2; i++ {
		if d, err := url.PathUnescape(p); err == nil {
			p = d
		}
	}
	p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	p = strings.ReplaceAll(p, ";", "/")
	clean := path.Clean("/" + p)
	return clean == "/internal" || strings.HasPrefix(clean, "/internal/") || strings.Contains(clean+"/", "/internal/")
}

// raw sends one request exactly as written and returns the status code of
// the first response (0 when the gateway closed without answering).
func raw(t *testing.T, gw, req string) int {
	t.Helper()
	u, _ := url.Parse(gw)
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func get(target string) string {
	return "GET " + target + " HTTP/1.1\r\nHost: gw\r\nConnection: close\r\n\r\n"
}

func TestHostilePaths(t *testing.T) {
	rec := &recorder{}
	gw := newLiveRig(t, map[string]string{"API_PREFIX": "/api"}, rec)
	paths := []string{
		"/api/internal/x",
		"/api//internal/x",
		"/api/orders//internal/x",
		"/api/orders/../internal/x",
		"/api/orders/./internal/x",
		"/api/orders/%2e%2e/internal/x",
		"/api/orders/%2E%2E/internal/x",
		"/api/orders/.%2e/internal/x",
		"/api/orders/%2finternal%2fx",
		"/api/orders%2f..%2finternal/x",
		"/api/orders/%252e%252e/internal/x",
		"/api/orders/%69nternal/x",
		"/api/orders/INTERNAL/x",
		"/api/orders/InTeRnAl/x",
		"/api/orders/..;/internal/x",
		`/api/orders/..\internal\x`,
		"/api/orders/..%5cinternal%5cx",
		"/api/orders/..%5Cinternal%5Cx",
		"http://gw/api/orders/../internal/x",
		"/API/orders/x",
		"/api/../internal/x",
	}
	for _, p := range paths {
		code := raw(t, gw, get(p))
		if code >= 200 && code < 300 {
			t.Errorf("%s: answered %d; a path that can reach /internal/ must not succeed", p, code)
		}
	}
	for _, r := range rec.all() {
		if reachesInternal(r.URL.EscapedPath()) {
			t.Errorf("the upstream received %q, which can be read as an /internal/ path", r.URL.EscapedPath())
		}
	}
	// A plain route still works over the same raw connection.
	if code := raw(t, gw, get("/api/orders/42")); code != 200 {
		t.Fatalf("/api/orders/42: %d, want 200", code)
	}
}

func TestRequestSmuggling(t *testing.T) {
	rec := &recorder{}
	gw := newLiveRig(t, nil, rec)
	smuggled := "GET /internal/x HTTP/1.1\r\nHost: gw\r\n\r\n"
	cases := map[string]string{
		"Content-Length and Transfer-Encoding": "POST /orders/1 HTTP/1.1\r\nHost: gw\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n" + smuggled,
		"two different Content-Length":         "POST /orders/1 HTTP/1.1\r\nHost: gw\r\nContent-Length: 4\r\nContent-Length: 40\r\n\r\nabcd" + smuggled,
		"chunked not last":                     "POST /orders/1 HTTP/1.1\r\nHost: gw\r\nTransfer-Encoding: chunked, identity\r\n\r\n0\r\n\r\n" + smuggled,
		"obfuscated Transfer-Encoding":         "POST /orders/1 HTTP/1.1\r\nHost: gw\r\nContent-Length: 4\r\nTransfer-Encoding : chunked\r\n\r\n0\r\n\r\n" + smuggled,
		"header folded onto the next line":     "POST /orders/1 HTTP/1.1\r\nHost: gw\r\nX-A: a\r\n Transfer-Encoding: chunked\r\nContent-Length: 4\r\n\r\nabcd" + smuggled,
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			u, _ := url.Parse(gw)
			conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.WriteString(conn, req)
			// Read every response the connection gives back.
			br := bufio.NewReader(conn)
			for {
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					break
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		})
	}
	for _, r := range rec.all() {
		if reachesInternal(r.URL.EscapedPath()) {
			t.Errorf("a smuggled request reached the upstream at %q", r.URL.EscapedPath())
		}
	}
}

func TestSecretHeadersCannotBeSmuggled(t *testing.T) {
	rec := &recorder{}
	gw := newLiveRig(t, nil, rec)
	reqs := []string{
		// Two copies, odd case.
		"GET /orders/1 HTTP/1.1\r\nHost: gw\r\nx-internal-token: a\r\nX-INTERNAL-TOKEN: b\r\nx-gateway-secret: c\r\nConnection: close\r\n\r\n",
		// Named as hop-by-hop, hoping the proxy drops something else.
		"GET /orders/1 HTTP/1.1\r\nHost: gw\r\nConnection: close, X-Forwarded-For\r\nX-Internal-Token: a\r\nX-Forwarded-For: 6.6.6.6\r\n\r\n",
		// As chunked trailers.
		"POST /orders/1 HTTP/1.1\r\nHost: gw\r\nTransfer-Encoding: chunked\r\nTrailer: X-Internal-Token, X-Gateway-Secret\r\nConnection: close\r\n\r\n" +
			"1\r\na\r\n0\r\nX-Internal-Token: a\r\nX-Gateway-Secret: b\r\n\r\n",
	}
	for _, req := range reqs {
		raw(t, gw, req)
	}
	got := rec.all()
	if len(got) != len(reqs) {
		t.Fatalf("upstream saw %d requests, want %d", len(got), len(reqs))
	}
	for i, r := range got {
		for _, h := range strippedHeaders {
			if v := r.Header.Values(h); len(v) > 0 {
				t.Errorf("request %d: header %s reached the upstream: %q", i, h, v)
			}
			if v := r.Trailer.Values(h); len(v) > 0 {
				t.Errorf("request %d: trailer %s reached the upstream: %q", i, h, v)
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "127.0.0.1" {
			t.Errorf("request %d: X-Forwarded-For = %q, want the peer 127.0.0.1", i, xff)
		}
	}
}

// TestSpoofedAddressesDoNotEscapeTheRateLimit: an untrusted client cannot
// pick its own rate-limit bucket with X-Forwarded-For, X-Real-IP or
// Forwarded, and a weft service behind the gateway (httpx.GetIP) sees the
// real peer whatever the client sent.
func TestSpoofedAddressesDoNotEscapeTheRateLimit(t *testing.T) {
	var mu sync.Mutex
	var ips []string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ips = append(ips, httpx.GetIP(r))
		mu.Unlock()
	})
	g := newRig(t, map[string]string{"RATE_LIMIT_PER_MIN": "3"}, orders, up)
	limited := false
	for i := 0; i < 6; i++ {
		fake := "10.0.0." + strconv.Itoa(i+1)
		r := send(t, "GET", g.url+"/orders/1", "X-Forwarded-For", fake, "X-Real-IP", fake, "Forwarded", "for="+fake)
		if r.StatusCode == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Fatal("six requests with six spoofed addresses all passed a limit of 3: the client chose its bucket")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ip := range ips {
		if ip != "127.0.0.1" {
			t.Errorf("a weft service behind the gateway saw client address %q, want the peer 127.0.0.1", ip)
		}
	}
}

func TestOversizeRequests(t *testing.T) {
	rec := &recorder{}
	gw := newLiveRig(t, nil, rec)
	big := strings.Repeat("a", 70<<10) // over the 64 KiB header limit
	if code := raw(t, gw, "GET /orders/1 HTTP/1.1\r\nHost: gw\r\nX-Big: "+big+"\r\nConnection: close\r\n\r\n"); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("oversize header: %d, want 431", code)
	}
	if code := raw(t, gw, "GET /orders/"+big+" HTTP/1.1\r\nHost: gw\r\nConnection: close\r\n\r\n"); code < 400 {
		t.Errorf("oversize request line: %d, want an error", code)
	}
	if len(rec.all()) != 0 {
		t.Errorf("an oversize request reached the upstream")
	}
}

func TestHostileOrigins(t *testing.T) {
	g := newRig(t, map[string]string{"CORS_ORIGINS": "https://app.example.com"}, orders, nil)
	hostile := []string{
		"https://app.example.com.evil.com",
		"https://evil.com/https://app.example.com",
		"https://evilapp.example.com",
		"http://app.example.com",
		"https://app.example.com:8443",
		"null",
		"*",
	}
	for _, o := range hostile {
		pre := send(t, "OPTIONS", g.url+"/orders/1", "Origin", o, "Access-Control-Request-Method", "DELETE")
		if pre.StatusCode != http.StatusForbidden || pre.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("preflight from %q: %d, Allow-Origin %q; want 403 and none", o, pre.StatusCode, pre.Header.Get("Access-Control-Allow-Origin"))
		}
		simple := send(t, "GET", g.url+"/orders/1", "Origin", o)
		if v := simple.Header.Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("GET from %q got Access-Control-Allow-Origin %q", o, v)
		}
		if simple.Header.Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("GET from %q got Access-Control-Allow-Credentials", o)
		}
	}
	ok := send(t, "OPTIONS", g.url+"/orders/1", "Origin", "https://app.example.com", "Access-Control-Request-Method", "DELETE")
	if ok.StatusCode != http.StatusNoContent || ok.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("allowed preflight: %d, Allow-Origin %q", ok.StatusCode, ok.Header.Get("Access-Control-Allow-Origin"))
	}
}

// TestWebSocketOriginThroughTheGateway: the gateway passes upgrades on and
// the service's hub (kit/ws, WS_ORIGINS) decides; a foreign origin must not
// get a socket through the gateway, and an allowed one must.
func TestWebSocketOriginThroughTheGateway(t *testing.T) {
	hub := ws.NewHub(ws.Options{AllowedOrigins: []string{"https://app.example.com"}})
	t.Cleanup(hub.Close)
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.URL.Query().Get("u")
		_ = hub.Serve(w, r, ws.Identity{UserID: uid, SID: "sid-" + uid}, func(*ws.Conn, []byte) {})
	})
	g := newRig(t, map[string]string{"CORS_ORIGINS": "https://evil.example"}, orders, up)
	u := "ws" + strings.TrimPrefix(g.url, "http") + "/orders/ws?u=alice"
	for _, o := range []string{"https://evil.example", "https://app.example.com.evil.example", "null"} {
		if c, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Origin": {o}}); err == nil {
			c.Close()
			t.Errorf("origin %q opened a WebSocket through the gateway", o)
		}
	}
	c, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("allowed origin through the gateway: %v", err)
	}
	c.Close()
}

// TestAppendingProxyCannotBeUsedToPickABucket: behind a trusted proxy that
// appends to X-Forwarded-For, what the client wrote stays on the left and must
// not choose the rate-limit bucket.
func TestAppendingProxyCannotBeUsedToPickABucket(t *testing.T) {
	g := newRig(t, map[string]string{"RATE_LIMIT_PER_MIN": "3", "TRUSTED_PROXIES": "127.0.0.1"}, orders, nil)
	passed := 0
	for i := 0; i < 12; i++ {
		xff := "10.0.0." + strconv.Itoa(i+1) + ", 203.0.113.7"
		if r := send(t, "GET", g.url+"/orders/1", "X-Forwarded-For", xff); r.StatusCode == http.StatusOK {
			passed++
		}
	}
	if passed != 3 {
		t.Fatalf("%d of 12 requests from one client passed a limit of 3", passed)
	}
}

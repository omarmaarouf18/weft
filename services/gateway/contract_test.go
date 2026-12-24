package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// The guarantees of docs/gateway.md, one test each. A test is registered
// with guarantee("G3", ...); TestEveryGuaranteeHasATest compares the ids it
// ran with the ids on the page.

var (
	ranMu sync.Mutex
	ran   = map[string]bool{}
)

func guarantee(t *testing.T, id string, fn func(t *testing.T)) {
	t.Helper()
	t.Run(id, func(t *testing.T) {
		ranMu.Lock()
		ran[id] = true
		ranMu.Unlock()
		fn(t)
	})
}

// seen is what an upstream observed about one request.
type seen struct {
	path, rawQuery, host, method string
	hdr                          http.Header
	body                         int64
}

type rig struct {
	url  string // the gateway
	last func() seen
}

// newRig starts a gateway whose ROUTES point at the given upstream (or a
// default one that records requests) and returns its URL.
func newRig(t *testing.T, env map[string]string, routes func(upstream string) string, up http.Handler) *rig {
	t.Helper()
	var mu sync.Mutex
	var last seen
	if up == nil {
		up = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			mu.Lock()
			last = seen{path: r.URL.Path, rawQuery: r.URL.RawQuery, host: r.Host, method: r.Method, hdr: r.Header.Clone(), body: n}
			mu.Unlock()
			_, _ = io.WriteString(w, "ok")
		})
	}
	backend := httptest.NewServer(up)
	t.Cleanup(backend.Close)
	e := map[string]string{"APP_ENV": "test", "ROUTES": routes(backend.URL), "RATE_LIMIT_PER_MIN": "1000"}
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
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &rig{url: srv.URL, last: func() seen { mu.Lock(); defer mu.Unlock(); return last }}
}

func orders(up string) string { return "/orders/=" + up }

func send(t *testing.T, method, url string, hdr ...string) *http.Response {
	t.Helper()
	return sendB(t, method, url, nil, hdr...)
}

func sendB(t *testing.T, method, url string, body io.Reader, hdr ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestGatewayGuarantees(t *testing.T) {
	guarantee(t, "G1", func(t *testing.T) {
		for _, bad := range []string{"", "orders=http://x", "/orders=http://x", "/orders/=ftp://x", "/orders/=http://", "/internal/=http://x", "/a/internal/=http://x"} {
			if _, err := ParseRoutes(bad); err == nil {
				t.Errorf("ROUTES %q must be refused", bad)
			}
		}
		g := newRig(t, nil, func(u string) string { return "/orders/=" + u + ",/orders/admin/=" + u + "/admin" }, nil)
		if r := send(t, "GET", g.url+"/orders/1"); r.StatusCode != 200 || g.last().path != "/orders/1" {
			t.Fatalf("/orders/1: %d, upstream saw %q (the prefix stays in the forwarded path)", r.StatusCode, g.last().path)
		}
		if r := send(t, "GET", g.url+"/orders"); r.StatusCode != 200 || g.last().path != "/orders" {
			t.Fatalf("/orders: %d, upstream saw %q", r.StatusCode, g.last().path)
		}
		if r := send(t, "GET", g.url+"/ordersX"); r.StatusCode != 404 {
			t.Fatalf("/ordersX: %d, want 404", r.StatusCode)
		}
		if send(t, "GET", g.url+"/orders/admin/x"); g.last().path != "/admin/orders/admin/x" {
			t.Fatalf("longest prefix wins and the target path goes in front: upstream saw %q", g.last().path)
		}
		r := send(t, "GET", g.url+"/nothing")
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != 404 || strings.TrimSpace(string(b)) != `{"error":"not found"}` {
			t.Fatalf("no route: %d %s", r.StatusCode, b)
		}
	})

	guarantee(t, "G2", func(t *testing.T) {
		g := newRig(t, map[string]string{"API_PREFIX": "/api/v1"}, orders, nil)
		if r := send(t, "GET", g.url+"/api/v1/orders/42"); r.StatusCode != 200 || g.last().path != "/orders/42" {
			t.Fatalf("with the prefix: %d, upstream saw %q", r.StatusCode, g.last().path)
		}
		if got := g.last().hdr.Get("X-Forwarded-Prefix"); got != "/api/v1/orders/" {
			t.Errorf("X-Forwarded-Prefix = %q, want /api/v1/orders/", got)
		}
		for _, p := range []string{"/orders/42", "/api/v2/orders/42", "/api/v1"} {
			if r := send(t, "GET", g.url+p); r.StatusCode != 404 {
				t.Errorf("%s: %d, want 404", p, r.StatusCode)
			}
		}
	})

	guarantee(t, "G3", func(t *testing.T) {
		g := newRig(t, map[string]string{"API_PREFIX": "/api"}, orders, nil)
		for _, p := range []string{"/api/orders/internal/x", "/api/orders/INTERNAL/x", "/api/orders/Internal/x", "/api/internal", "/api/internal/x", "/internal/orders/1"} {
			if r := send(t, "GET", g.url+p); r.StatusCode != 404 {
				t.Errorf("%s: %d, want 404", p, r.StatusCode)
			}
		}
	})

	guarantee(t, "G4", func(t *testing.T) {
		g := newRig(t, nil, orders, nil)
		for _, p := range []string{"/orders/%2e%2e/internal/x", "/orders/%2E%2E/x", "/orders/a%2fb", "/orders/a%2Fb", "/orders/a%5cb", "/orders/a%5Cb"} {
			if r := send(t, "GET", g.url+p); r.StatusCode != 404 {
				t.Errorf("%s: %d, want 404", p, r.StatusCode)
			}
		}
		if g.last().path != "" {
			t.Errorf("an encoded path reached the upstream: %q", g.last().path)
		}
	})

	guarantee(t, "G5", func(t *testing.T) {
		g := newRig(t, nil, orders, nil)
		send(t, "GET", g.url+"/orders/1", "X-Internal-Token", "forged", "X-Gateway-Secret", "forged")
		for _, h := range []string{"X-Internal-Token", "X-Gateway-Secret"} {
			if v := g.last().hdr.Get(h); v != "" {
				t.Errorf("%s reached the upstream: %q", h, v)
			}
		}
		// Case does not matter to Go's header map, but spell it the way a client might.
		req, _ := http.NewRequest("GET", g.url+"/orders/1", nil)
		req.Header["x-internal-token"] = []string{"forged"}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if v := g.last().hdr.Get("X-Internal-Token"); v != "" {
			t.Errorf("a lower-case x-internal-token reached the upstream: %q", v)
		}
	})

	guarantee(t, "G6", func(t *testing.T) {
		untrusted := newRig(t, nil, orders, nil)
		send(t, "GET", untrusted.url+"/orders/1", "X-Forwarded-For", "6.6.6.6, 7.7.7.7")
		if got := untrusted.last().hdr.Get("X-Forwarded-For"); got != "127.0.0.1" {
			t.Errorf("an untrusted peer's X-Forwarded-For must be replaced by the peer address; upstream saw %q", got)
		}
		trusted := newRig(t, map[string]string{"TRUSTED_PROXIES": "127.0.0.1"}, orders, nil)
		send(t, "GET", trusted.url+"/orders/1", "X-Forwarded-For", "6.6.6.6, 203.0.113.7")
		if got := trusted.last().hdr.Get("X-Forwarded-For"); got != "203.0.113.7" {
			t.Errorf("the entry the trusted proxy added must be used alone; upstream saw %q", got)
		}
		send(t, "GET", trusted.url+"/orders/1", "X-Forwarded-For", "6.6.6.6, 203.0.113.7, 127.0.0.1")
		if got := trusted.last().hdr.Get("X-Forwarded-For"); got != "203.0.113.7" {
			t.Errorf("trusted addresses are skipped from the right; upstream saw %q", got)
		}
		// A CIDR range trusts every proxy address inside it (#144).
		ranged := newRig(t, map[string]string{"TRUSTED_PROXIES": "10.0.0.0/8, 127.0.0.0/8"}, orders, nil)
		send(t, "GET", ranged.url+"/orders/1", "X-Forwarded-For", "203.0.113.8")
		if got := ranged.last().hdr.Get("X-Forwarded-For"); got != "203.0.113.8" {
			t.Errorf("a proxy inside a trusted CIDR range must be believed; upstream saw %q", got)
		}
		send(t, "GET", trusted.url+"/orders/1", "X-Forwarded-For", "not-an-ip")
		if got := trusted.last().hdr.Get("X-Forwarded-For"); got != "127.0.0.1" {
			t.Errorf("an invalid entry falls back to the peer; upstream saw %q", got)
		}
		// Other client-address headers cannot carry a forged address either.
		send(t, "GET", untrusted.url+"/orders/1", "X-Real-IP", "6.6.6.6", "Forwarded", "for=6.6.6.6")
		s := untrusted.last()
		if got := s.hdr.Get("X-Real-IP"); got != "127.0.0.1" {
			t.Errorf("X-Real-IP must be the same address as X-Forwarded-For; upstream saw %q", got)
		}
		if got := s.hdr.Get("Forwarded"); got != "" {
			t.Errorf("a client's Forwarded header must not reach the upstream; upstream saw %q", got)
		}
	})

	guarantee(t, "G7", func(t *testing.T) {
		var gw string
		g := newRig(t, nil, orders, nil)
		gw = g.url
		sendB(t, "POST", gw+"/orders/1?x=1&y=two", strings.NewReader("payload"), "Authorization", "Bearer tok", "Cookie", "a=b", "X-Request-ID", "rid-9", "X-Custom", "kept")
		s := g.last()
		if s.method != "POST" || s.rawQuery != "x=1&y=two" || s.body != 7 {
			t.Errorf("method/query/body = %s %q %d", s.method, s.rawQuery, s.body)
		}
		if s.hdr.Get("Authorization") != "Bearer tok" || s.hdr.Get("Cookie") != "a=b" || s.hdr.Get("X-Custom") != "kept" {
			t.Errorf("headers were not passed through: %v", s.hdr)
		}
		if !strings.HasPrefix(s.host, "127.0.0.1:") || s.host == strings.TrimPrefix(gw, "http://") {
			t.Errorf("Host = %q, want the upstream's host, not the gateway's %q", s.host, gw)
		}
		if s.hdr.Get("X-Request-ID") != "rid-9" {
			t.Errorf("a valid client X-Request-ID must be kept, got %q", s.hdr.Get("X-Request-ID"))
		}
		r := send(t, "GET", gw+"/orders/1", "X-Request-ID", "has space and ###")
		fresh := g.last().hdr.Get("X-Request-ID")
		if fresh == "" || strings.Contains(fresh, " ") || r.Header.Get("X-Request-ID") != fresh {
			t.Errorf("an invalid id is replaced and the same one is on the response: upstream %q, response %q", fresh, r.Header.Get("X-Request-ID"))
		}
	})

	guarantee(t, "G8", func(t *testing.T) {
		g := newRig(t, map[string]string{"RATE_LIMIT_PER_MIN": "3", "TRUSTED_PROXIES": "127.0.0.1"}, orders, nil)
		// Requests that match no route are not counted.
		for i := 0; i < 10; i++ {
			send(t, "GET", g.url+"/nothing")
		}
		for i := 0; i < 3; i++ {
			if r := send(t, "GET", g.url+"/orders/1", "X-Forwarded-For", "198.51.100.1"); r.StatusCode != 200 {
				t.Fatalf("request %d: %d, want 200", i+1, r.StatusCode)
			}
		}
		g.last() // keep the last upstream observation
		r := send(t, "GET", g.url+"/orders/1", "X-Forwarded-For", "198.51.100.1")
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != 429 || strings.TrimSpace(string(b)) != `{"code":"rate_limited","error":"too many requests"}` {
			t.Fatalf("over the limit: %d %s", r.StatusCode, b)
		}
		if secs, err := strconv.Atoi(r.Header.Get("Retry-After")); err != nil || secs < 1 {
			t.Errorf("Retry-After = %q, want whole seconds", r.Header.Get("Retry-After"))
		}
		// Another client address has its own budget.
		if r := send(t, "GET", g.url+"/orders/1", "X-Forwarded-For", "198.51.100.2"); r.StatusCode != 200 {
			t.Errorf("a different client got %d, want 200", r.StatusCode)
		}
		// 0 turns the limit off.
		off := newRig(t, map[string]string{"RATE_LIMIT_PER_MIN": "0"}, orders, nil)
		for i := 0; i < 20; i++ {
			if r := send(t, "GET", off.url+"/orders/1"); r.StatusCode != 200 {
				t.Fatalf("RATE_LIMIT_PER_MIN=0: request %d got %d", i+1, r.StatusCode)
			}
		}
		// Fail closed without a store: covered with a real Redis in outage_test.go
		// (TestOutageRateLimitDeniesAtTheGatewayAndRecovers) and for the limiter in
		// kit/ratelimit TestNoStoreFailsClosed.
	})

	guarantee(t, "G9", func(t *testing.T) {
		g := newRig(t, map[string]string{"CORS_ORIGINS": "https://app.example.com", "RATE_LIMIT_PER_MIN": "2"}, orders, nil)
		pre := func(origin string) *http.Response {
			return send(t, "OPTIONS", g.url+"/orders/1", "Origin", origin, "Access-Control-Request-Method", "POST")
		}
		for i := 0; i < 5; i++ { // preflights are not counted
			r := pre("HTTPS://APP.example.com")
			if r.StatusCode != 204 {
				t.Fatalf("preflight %d: %d", i+1, r.StatusCode)
			}
			h := r.Header
			if h.Get("Access-Control-Allow-Origin") != "HTTPS://APP.example.com" || h.Get("Vary") != "Origin" ||
				h.Get("Access-Control-Allow-Methods") != "GET, POST, PUT, PATCH, DELETE, OPTIONS" ||
				h.Get("Access-Control-Allow-Headers") != "Authorization, Content-Type, X-Request-ID" ||
				h.Get("Access-Control-Max-Age") != "600" || h.Get("Access-Control-Expose-Headers") != "X-Request-ID, Retry-After" {
				t.Fatalf("preflight headers: %v", h)
			}
			if h.Get("Access-Control-Allow-Credentials") != "" {
				t.Fatal("Access-Control-Allow-Credentials must never be sent")
			}
		}
		if g.last().path != "" {
			t.Fatal("a preflight must not reach the upstream")
		}
		if r := pre("https://evil.example"); r.StatusCode != 403 || r.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("foreign preflight: %d %v", r.StatusCode, r.Header)
		}
		if r := send(t, "OPTIONS", g.url+"/orders/1", "Origin", "https://evil.example"); r.StatusCode != 403 {
			t.Errorf("a foreign OPTIONS without a request method: %d, want 403", r.StatusCode)
		}
		r := send(t, "GET", g.url+"/orders/1", "Origin", "https://evil.example")
		if r.StatusCode != 200 || r.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("a foreign GET is forwarded without CORS headers: %d %v", r.StatusCode, r.Header)
		}
		r = send(t, "GET", g.url+"/orders/1", "Origin", "https://app.example.com")
		if r.StatusCode != 200 || r.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || r.Header.Get("Vary") == "" {
			t.Errorf("an allowed origin's GET: %d %v", r.StatusCode, r.Header)
		}
	})

	guarantee(t, "G10", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		g := newRig(t, nil, func(string) string { return "/orders/=" + url }, nil)
		r := send(t, "GET", g.url+"/orders/1")
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != 502 || strings.TrimSpace(string(b)) != `{"code":"service_unavailable","error":"service unavailable"}` {
			t.Fatalf("unreachable upstream: %d %s", r.StatusCode, b)
		}
		if strings.Contains(string(b), "127.0.0.1") {
			t.Error("the upstream's address leaked into the response")
		}
	})

	guarantee(t, "G11", func(t *testing.T) {
		release := make(chan struct{})
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if websocket.IsWebSocketUpgrade(r) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer c.Close()
				for {
					mt, m, err := c.ReadMessage()
					if err != nil {
						return
					}
					_ = c.WriteMessage(mt, append([]byte("echo:"), m...))
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			<-release // the second event waits until the client has read the first
			_, _ = io.WriteString(w, "data: two\n\n")
		})
		g := newRig(t, nil, orders, up)

		resp := send(t, "GET", g.url+"/orders/events")
		line := make(chan string, 1)
		go func() {
			l, _ := bufio.NewReader(resp.Body).ReadString('\n')
			line <- l
		}()
		select {
		case l := <-line:
			if l != "data: one\n" {
				t.Errorf("first event = %q", l)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the first event was buffered: the gateway must stream")
		}
		close(release)

		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(g.url, "http")+"/orders/socket", nil)
		if err != nil {
			t.Fatalf("websocket through the gateway: %v", err)
		}
		defer c.Close()
		if err := c.WriteMessage(websocket.TextMessage, []byte("hi")); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, m, err := c.ReadMessage(); err != nil || string(m) != "echo:hi" {
			t.Fatalf("websocket echo = %q, %v", m, err)
		}
	})

	guarantee(t, "G12", func(t *testing.T) {
		g := newRig(t, nil, orders, nil)
		if r := send(t, "GET", g.url+"/healthz"); r.StatusCode != 200 {
			t.Errorf("/healthz: %d", r.StatusCode)
		}
		if g.last().path != "" {
			t.Error("/healthz must be answered by the gateway, not forwarded")
		}
		for _, p := range []string{"/readyz", "/metrics"} {
			if r := send(t, "GET", g.url+p); r.StatusCode != 404 {
				t.Errorf("%s on the public listener: %d, want 404", p, r.StatusCode)
			}
		}
	})

	guarantee(t, "G13", func(t *testing.T) {
		g := newRig(t, nil, orders, nil)
		ok := strings.NewReader(strings.Repeat("a", 9<<20))
		if r := sendB(t, "POST", g.url+"/orders/1", ok); r.StatusCode != 200 || g.last().body != 9<<20 {
			t.Fatalf("9 MiB: %d, upstream read %d bytes", r.StatusCode, g.last().body)
		}
		big := strings.NewReader(strings.Repeat("a", 11<<20))
		req, _ := http.NewRequest("POST", g.url+"/orders/1", big)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Fatalf("11 MiB succeeded with %d", resp.StatusCode)
			}
		}
		if g.last().body >= 11<<20 {
			t.Fatalf("the upstream received the whole 11 MiB body")
		}
	})
}

// TestEveryGuaranteeHasATest: the ids in docs/gateway.md and the tests above
// are the same set.
func TestEveryGuaranteeHasATest(t *testing.T) {
	doc, err := os.ReadFile("../../docs/gateway.md")
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, m := range regexp.MustCompile(`(?m)^\*\*(G\d+)\.`).FindAllStringSubmatch(string(doc), -1) {
		listed = append(listed, m[1])
	}
	if len(listed) == 0 {
		t.Fatal("no guarantees found in docs/gateway.md")
	}
	// Run after TestGatewayGuarantees (declared above, so it runs first).
	ranMu.Lock()
	defer ranMu.Unlock()
	var got []string
	for id := range ran {
		got = append(got, id)
	}
	sort.Strings(got)
	sort.Strings(listed)
	if strings.Join(got, ",") != strings.Join(listed, ",") {
		t.Fatalf("docs/gateway.md lists %v, tests ran for %v (run the whole package, not -run of one test)", listed, got)
	}
}

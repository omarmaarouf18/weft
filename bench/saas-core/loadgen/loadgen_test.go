package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentiles(t *testing.T) {
	us := make([]int64, 100)
	for i := range us {
		us[i] = int64(i+1) * 1000 // 1..100 ms
	}
	l := percentiles(us)
	if l.P50 != 50 || l.P95 != 95 || l.P99 != 99 || l.Max != 100 {
		t.Fatalf("unexpected percentiles: %+v", l)
	}
}

func TestPickHonoursWeights(t *testing.T) {
	reqs := []Request{{Path: "/a", Weight: 3}, {Path: "/b"}}
	counts := map[string]int{}
	for n := uint64(0); n < 400; n++ {
		counts[pick(reqs, n).Path]++
	}
	if counts["/a"] != 300 || counts["/b"] != 100 {
		t.Fatalf("weights not honoured: %v", counts)
	}
}

func fixtures(url string) *Fixtures {
	return &Fixtures{BaseURL: url, Tokens: map[string][]string{"user": {"t1", "t2"}}, Vars: map[string]string{"lat": "30.0"}}
}

func TestBuildExpandsVarsAndRotatesTokens(t *testing.T) {
	f := fixtures("http://x/")
	r0, err := f.build(Request{Path: "/s?lat={lat}", Role: "user"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, _ := f.build(Request{Path: "/s", Role: "user"}, 1)
	if r0.URL.String() != "http://x/s?lat=30.0" || r0.Header.Get("Authorization") != "Bearer t1" || r1.Header.Get("Authorization") != "Bearer t2" {
		t.Fatalf("got %s %q %q", r0.URL, r0.Header.Get("Authorization"), r1.Header.Get("Authorization"))
	}
	if _, err := f.build(Request{Path: "/s", Role: "owner"}, 0); err == nil {
		t.Fatal("a role without tokens must be an error, not an unauthenticated request")
	}
}

func TestRunHTTPClosedAndOpenLoop(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/limited" {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	f := fixtures(srv.URL)

	closed := &Scenario{Name: "closed", Concurrency: 4, Duration: "300ms", Requests: []Request{{Path: "/ok", Role: "user"}}}
	res, err := runHTTP(newClient(false), f, closed, 300*time.Millisecond, 0)
	if err != nil || res.OK == 0 || res.OK != res.Requests || res.Mode != "closed" {
		t.Fatalf("closed loop: %+v %v", res, err)
	}

	open := &Scenario{Name: "open", Rate: 200, Duration: "500ms", Requests: []Request{{Path: "/ok"}, {Path: "/limited"}}}
	res, err = runHTTP(newClient(false), f, open, 500*time.Millisecond, 0)
	if err != nil || res.Mode != "open" {
		t.Fatalf("open loop: %+v %v", res, err)
	}
	if res.Requests < 80 || res.Requests > 110 {
		t.Fatalf("open loop should send about 100 requests at 200/s for 0.5s, sent %d", res.Requests)
	}
	if res.Statuses["429"] == 0 || res.OK == res.Requests {
		t.Fatalf("429 must be counted as an error, got %v", res.Statuses)
	}
}

func TestOpenLoopCountsQueueingDelay(t *testing.T) {
	// A one-slot server that takes 20 ms per request serves 50/s; 100/s are due, so the queue grows.
	s := &Scenario{Name: "q", Rate: 100, Duration: "400ms", Requests: []Request{{Path: "/"}}}
	var busy atomic.Bool
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for !busy.CompareAndSwap(false, true) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		busy.Store(false)
	}))
	defer slow.Close()
	res, err := runHTTP(newClient(false), fixtures(slow.URL), s, 400*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.LatencyMS.P99 < 100 {
		t.Fatalf("a server that serves 50 req/s under 100 req/s of demand must show queueing in p99, got %+v", res.LatencyMS)
	}
}

func TestSSEHoldsConnections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	s := &Scenario{Name: "sse", Kind: "sse", Connections: 20, Duration: "300ms", Requests: []Request{{Path: "/stream", Role: "user"}}}
	res, err := runSSE(newClient(false), fixtures(srv.URL), s, 300*time.Millisecond)
	if err != nil || res.Connected != 20 {
		t.Fatalf("sse: %+v %v", res, err)
	}
}

func TestCompareAndSmoke(t *testing.T) {
	dir := t.TempDir()
	write := func(d string, tp float64) {
		_ = os.MkdirAll(filepath.Join(dir, d), 0o755)
		b := []byte(`{"scenario":"reads","mode":"open","requests":100,"ok":100,"ok_per_second":` + strconv.FormatFloat(tp, 'f', -1, 64) + `,"latency_ms":{"P50":1,"P95":2,"P99":3}}`)
		_ = os.WriteFile(filepath.Join(dir, d, "reads.json"), b, 0o644)
	}
	write("a", 100)
	write("b", 150)
	if err := cmdCompare([]string{"-base", filepath.Join(dir, "a"), "-new", filepath.Join(dir, "b")}); err != nil {
		t.Fatal(err)
	}
	if delta(100, 150) != "+50%" {
		t.Fatalf("delta: %s", delta(100, 150))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	fx, sc := filepath.Join(dir, "f.json"), filepath.Join(dir, "s.json")
	_ = os.WriteFile(fx, []byte(`{"base_url":"`+srv.URL+`"}`), 0o644)
	_ = os.WriteFile(sc, []byte(`{"name":"s","requests":[{"path":"/good"},{"path":"/bad"}]}`), 0o644)
	if err := cmdSmoke([]string{"-fixtures", fx, "-scenario", sc}); err == nil {
		t.Fatal("smoke must fail when a request is not 2xx")
	}
}

func TestBuildPutsTheTokenInTheQueryWhenAsked(t *testing.T) {
	f := fixtures("http://x/")
	r, err := f.build(Request{Path: "/stream?token={token}", Role: "user"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.URL.Query().Get("token"); got != "t2" {
		t.Fatalf("token query = %q, want t2", got)
	}
	if shown("/stream?token={token}") != "/stream?..." {
		t.Fatalf("a printed path must not carry the query: %q", shown("/stream?token={token}"))
	}
}

func TestSmokeDoesNotWaitForAStreamToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") == "" {
			w.WriteHeader(400) // what the notification service answers without ?token=
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // never ends on its own
	}))
	defer srv.Close()
	dir := t.TempDir()
	fx := filepath.Join(dir, "f.json")
	_ = os.WriteFile(fx, []byte(`{"base_url":"`+srv.URL+`","tokens":{"user":["t1"]}}`), 0o644)
	run := func(path string) error {
		sc := filepath.Join(dir, "s.json")
		_ = os.WriteFile(sc, []byte(`{"name":"s","kind":"sse","requests":[{"path":"`+path+`","role":"user"}]}`), 0o644)
		return cmdSmoke([]string{"-fixtures", fx, "-scenario", sc})
	}
	done := make(chan error, 2)
	go func() { done <- run("/stream?token={token}") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a live stream must pass the smoke check: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("smoke waited for the stream to end")
	}
	if err := run("/stream"); err == nil {
		t.Fatal("a stream answering 400 must fail the smoke check")
	}
}

func TestRequestsSpreadOverClientAddresses(t *testing.T) {
	f := Fixtures{BaseURL: "http://stack"}
	perIP := map[string]int{}
	for n := uint64(0); n < 10*requestsPerClient; n++ {
		req, err := f.build(Request{Path: "/health"}, n)
		if err != nil {
			t.Fatal(err)
		}
		ip := req.Header.Get("X-Forwarded-For")
		if !strings.HasPrefix(ip, "198.18.") && !strings.HasPrefix(ip, "198.19.") {
			t.Fatalf("request %d claims %q, outside 198.18.0.0/15", n, ip)
		}
		perIP[ip]++
	}
	if len(perIP) != 10 {
		t.Fatalf("%d requests came from %d addresses, want 10", 10*requestsPerClient, len(perIP))
	}
	for ip, n := range perIP {
		if n != requestsPerClient {
			t.Fatalf("%s sent %d requests, want %d", ip, n, requestsPerClient)
		}
	}
}

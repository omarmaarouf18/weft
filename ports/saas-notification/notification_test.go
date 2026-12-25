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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
)

const reviewerTok = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fakeAuth stands in for auth-service.
type fakeAuth struct {
	mu         sync.Mutex
	users      map[string]authUser
	devices    map[string][]map[string]string
	audience   []string
	down       atomic.Bool
	unregister []string
	// reviewerIPs is the X-Console-Client-IP of each reviewer check.
	reviewerIPs []string
	// internalTokens is the X-Internal-Token of each call, "" when absent.
	internalTokens []string
}

func (f *fakeAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.internalTokens = append(f.internalTokens, r.Header.Get("X-Internal-Token"))
	switch r.URL.Path {
	case "/auth/user":
		id := r.URL.Query().Get("id")
		u, ok := f.users[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		out := map[string]any{"id": u.ID, "role": u.Role, "tenant_id": u.TenantID, "is_active": u.IsActive}
		if d := f.devices[id]; d != nil {
			out["device_tokens"] = d
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/auth/reviewer/verify":
		f.reviewerIPs = append(f.reviewerIPs, r.Header.Get("X-Console-Client-IP"))
		if r.Header.Get("X-Reviewer-Token") != reviewerTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "rev-1", "name": "Rana"})
	case "/auth/internal/audience-lookup":
		var req struct {
			Page, Limit int
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ids := f.audience
		if req.Page > 1 {
			ids = nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"user_ids": ids, "total": len(f.audience), "page": req.Page, "limit": req.Limit})
	case "/auth/internal/device-token/unregister":
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.unregister = append(f.unregister, b["token"])
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type env struct {
	t      *testing.T
	srv    *httptest.Server
	auth   *fakeAuth
	store  store.Store
	jwt    *jwt.Manager
	svc    *service.Service
	authTS *httptest.Server
}

func newEnv(t *testing.T) *env { return newEnvWith(t, nil) }

// newEnvWith is newEnv with extra environment variables.
func newEnvWith(t *testing.T, extra map[string]string) *env { return newEnvLimits(t, extra, nil) }

// newEnvLimits is newEnvWith with another limiter store (nil keeps the default).
func newEnvLimits(t *testing.T, extra map[string]string, limits ratelimit.Store) *env {
	t.Helper()
	return newEnvStore(t, extra, limits, store.NewMemory())
}

// newEnvStore is newEnvLimits with another store.
func newEnvStore(t *testing.T, extra map[string]string, limits ratelimit.Store, st store.Store) *env {
	t.Helper()
	fa := &fakeAuth{users: map[string]authUser{}, devices: map[string][]map[string]string{}}
	authTS := httptest.NewServer(fa)
	t.Cleanup(authTS.Close)
	k, _ := jwt.GenerateSigningKey("notif-test")
	sk, _ := jwt.NewSigningKeys(k)
	vars := map[string]string{
		"APP_ENV": "test", "JWT_PUBLIC_KEYS": sk.Public()[0].String(), "AUTH_SERVICE_URL": authTS.URL,
		"ALLOWED_ORIGIN": "https://app.example.com",
	}
	for k, v := range extra {
		vars[k] = v
	}
	s, err := service.New("notification-service", service.WithGetenv(func(k string) string { return vars[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if limits != nil {
		s.Limits = limits
	}
	if err := wire(s, st); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	m, err := jwt.New(jwt.Options{Keys: sk, Store: s.KV, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, srv: srv, auth: fa, store: st, jwt: m, svc: s, authTS: authTS}
}

func (e *env) addUser(id, tenant, role string) string {
	e.auth.mu.Lock()
	e.auth.users[id] = authUser{ID: id, Role: role, TenantID: tenant, IsActive: true}
	e.auth.mu.Unlock()
	tok, err := e.jwt.Issue(jwt.Subject{UserID: id, Email: id + "@example.com"})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) do(method, path string, body any, hdr ...string) (int, map[string]any) {
	e.t.Helper()
	var b io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		b = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, b)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"_raw": string(raw)}
	}
	return resp.StatusCode, out
}

func bearer(tok string) []string { return []string{"Authorization", "Bearer " + tok} }

// sse is an open event stream.
type sse struct {
	resp   *http.Response
	events chan [2]string // event name, data
	ids    chan string    // the id field of each event, "" when it has none
}

func (e *env) stream(tok string) *sse { return e.streamFrom(e.srv.URL, tok, "") }

// streamFrom opens a stream at base, resuming after lastEventID when set.
func (e *env) streamFrom(base, tok, lastEventID string) *sse {
	e.t.Helper()
	req, err := http.NewRequest("GET", base+"/notifications/stream?token="+url.QueryEscape(tok), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("stream: %d %s", resp.StatusCode, b)
	}
	s := &sse{resp: resp, events: make(chan [2]string, 256), ids: make(chan string, 256)}
	e.t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		var name, id string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				name, id = strings.TrimPrefix(line, "event: "), ""
			case strings.HasPrefix(line, "id: "):
				id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				s.ids <- id
				s.events <- [2]string{name, strings.TrimPrefix(line, "data: ")}
			}
		}
	}()
	return s
}

func (s *sse) next(t *testing.T) (string, map[string]any) {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatal("stream closed")
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(ev[1]), &m)
		return ev[0], m
	case <-time.After(3 * time.Second):
		t.Fatal("no event within 3s")
	}
	return "", nil
}

func (s *sse) none(t *testing.T) {
	t.Helper()
	select {
	case ev := <-s.events:
		t.Fatalf("unexpected event %v", ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func (s *sse) closed(t *testing.T) {
	t.Helper()
	select {
	case _, ok := <-s.events:
		if ok {
			t.Fatal("unexpected event")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream still open")
	}
}

func TestStreamDeliversScopedNotifications(t *testing.T) {
	e := newEnv(t)
	ann := e.stream(e.addUser("ann", "t1", "user"))
	bob := e.stream(e.addUser("bob", "t1", "employee"))
	cy := e.stream(e.addUser("cy", "t2", "user"))
	for _, s := range []*sse{ann, bob, cy} {
		name, data := s.next(t)
		if name != "connected" || data["client_id"] == "" {
			t.Fatalf("first event = %s %v", name, data)
		}
	}

	// A recipient gets it whatever the tenant; others do not.
	code, out := e.do("POST", "/notifications/send", map[string]any{
		"tenant_id": "t9", "user_id": "ann", "title": "Hi", "body": "There", "type": "status_update", "job_id": "j1"})
	if code != 200 || out["message"] != "notification dispatched" {
		t.Fatalf("send = %d %v", code, out)
	}
	name, data := ann.next(t)
	if name != "notification" || data["title"] != "Hi" || data["event_type"] != "status_update" || data["tenant_id"] != "t9" {
		t.Fatalf("ann got %s %v", name, data)
	}
	if _, leaked := data["roles"]; leaked {
		t.Fatalf("routing metadata leaked to the client: %v", data)
	}
	bob.none(t)
	cy.none(t)

	// A tenant broadcast reaches that tenant only, narrowed by roles.
	e.do("POST", "/notifications/send", map[string]any{"tenant_id": "t1", "title": "T", "body": "B", "roles": []string{"employee"}})
	if _, d := bob.next(t); d["title"] != "T" || d["type"] != "popup" {
		t.Fatalf("bob got %v", d)
	}
	ann.none(t)
	cy.none(t)

	// A global notification reaches everyone.
	e.do("POST", "/notifications/send", map[string]any{"global": true, "title": "G", "body": "B"})
	for _, s := range []*sse{ann, bob, cy} {
		if _, d := s.next(t); d["title"] != "G" {
			t.Fatalf("got %v", d)
		}
	}
}

func TestStreamErrors(t *testing.T) {
	e := newEnv(t)
	get := func(q string) (int, map[string]any) { return e.do("GET", "/notifications/stream"+q, nil) }
	if code, out := get(""); code != 400 || out["error"] != "token required" {
		t.Fatalf("no token = %d %v", code, out)
	}
	if code, out := get("?token=garbage"); code != 403 || out["error"] != "invalid or inactive token" {
		t.Fatalf("bad token = %d %v", code, out)
	}
	tok := e.addUser("ann", "t1", "user")
	e.auth.mu.Lock()
	e.auth.users["ann"] = authUser{ID: "ann", TenantID: "t1", Role: "user", IsActive: false}
	e.auth.mu.Unlock()
	if code, _ := get("?token=" + tok); code != 403 {
		t.Fatalf("inactive user = %d, want 403", code)
	}
	e.auth.down.Store(true)
	tok2 := e.addUser("bob", "t1", "user")
	if code, out := get("?token=" + tok2); code != 503 || out["error"] != "service_unavailable" {
		t.Fatalf("auth down = %d %v", code, out)
	}
}

func TestStreamLimitsPerTenant(t *testing.T) {
	e := newEnv(t)
	tok := e.addUser("ann", "t1", "user")
	for range maxStreamsPerTenant {
		e.stream(tok)
	}
	code, out := e.do("GET", "/notifications/stream?token="+url.QueryEscape(tok), nil)
	if code != 429 || !strings.Contains(out["message"].(string), "concurrent stream limit") {
		t.Fatalf("over the cap = %d %v", code, out)
	}
	// Another tenant is unaffected.
	e.stream(e.addUser("bob", "t2", "user"))
}

// downLimits is a limiter store that cannot be reached.
type downLimits struct{ ratelimit.Store }

func (downLimits) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("dial tcp 10.0.0.7:6379: connection refused")
}

// An outage of the limiter store denies, but as an outage (503) and not as if
// the client had sent too much (429).
func TestLimiterOutageAnswers503(t *testing.T) {
	e := newEnvLimits(t, nil, downLimits{})
	tok := e.addUser("ann", "t1", "user")
	for _, tc := range []struct {
		name, method, path string
		body               any
		hdr                []string
	}{
		{"stream", "GET", "/notifications/stream?token=" + url.QueryEscape(tok), nil, nil},
		{"send", "POST", "/notifications/send", map[string]any{"tenant_id": "t1", "title": "t", "body": "b"}, nil},
		{"admin send", "POST", "/admin/notifications/send", map[string]any{
			"reason": "r", "audience": map[string]any{"kind": "user", "user_id": "u1"},
			"title": map[string]string{"ar": "ع", "en": "T"}, "body": map[string]string{"ar": "ن", "en": "B"},
		}, []string{"X-Reviewer-Token", reviewerTok}},
	} {
		code, out := e.do(tc.method, tc.path, tc.body, tc.hdr...)
		if msg, _ := out["error"].(string); code != 503 || out["code"] != "service_unavailable" || !strings.HasPrefix(msg, "rate limiter unavailable") {
			t.Errorf("%s = %d %v, want 503 from the limiter", tc.name, code, out)
		}
		if strings.Contains(fmt.Sprint(out), "10.0.0.7") {
			t.Errorf("%s leaks the cause: %v", tc.name, out)
		}
	}
}

func TestStreamEndsWhenTokenRevoked(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = 40 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = old })
	e := newEnv(t)
	s := e.stream(e.addUser("ann", "t1", "user"))
	s.next(t)
	if err := e.jwt.RevokeAllUserTokens(context.Background(), "ann"); err != nil {
		t.Fatal(err)
	}
	s.closed(t)
}

func TestStreamEndsOnAccountSuspended(t *testing.T) {
	e := newEnv(t)
	s := e.stream(e.addUser("ann", "t1", "user"))
	other := e.stream(e.addUser("bob", "t1", "user"))
	s.next(t)
	other.next(t)
	if err := e.svc.PubSub.Publish(context.Background(), "account:events", []byte(`{"action":"ACCOUNT_SUSPENDED","user_id":"ann"}`)); err != nil {
		t.Fatal(err)
	}
	s.closed(t)
	other.none(t)
}

func TestHistoryReadAndDismiss(t *testing.T) {
	e := newEnv(t)
	tok := e.addUser("ann", "t1", "user")
	for _, title := range []string{"one", "two", "three"} {
		e.do("POST", "/notifications/send", map[string]any{"tenant_id": "t1", "user_id": "ann", "title": title, "body": "b", "type": "job_alert", "job_id": "j7"})
		time.Sleep(2 * time.Millisecond)
	}
	e.do("POST", "/notifications/send", map[string]any{"tenant_id": "t1", "user_id": "someone-else", "title": "private", "body": "b"})

	code, out := e.do("GET", "/notifications/history?limit=2", nil, bearer(tok)...)
	items := out["notifications"].([]any)
	if code != 200 || len(items) != 2 || out["has_more"] != true {
		t.Fatalf("history = %d %v", code, out)
	}
	first := items[0].(map[string]any)
	if first["title"] != "three" || first["is_read"] != false || first["event_type"] != "job_alert" {
		t.Fatalf("first = %v", first)
	}
	if _, leaked := first["roles"]; leaked {
		t.Fatalf("routing metadata in history: %v", first)
	}

	id := first["id"].(string)
	if code, _ := e.do("POST", "/notifications/"+id+"/read", nil, bearer(tok)...); code != 200 {
		t.Fatalf("read = %d", code)
	}
	if code, _ := e.do("POST", "/notifications/nope/read", nil, bearer(tok)...); code != 404 {
		t.Fatalf("read unknown = %d, want 404", code)
	}
	_, out = e.do("GET", "/notifications/history", nil, bearer(tok)...)
	if got := out["notifications"].([]any)[0].(map[string]any); got["is_read"] != true || len(out["notifications"].([]any)) != 3 {
		t.Fatalf("after read = %v", out)
	}
	if code, _ := e.do("DELETE", "/notifications/"+id, nil, bearer(tok)...); code != 200 {
		t.Fatalf("delete = %d", code)
	}
	if code, _ := e.do("DELETE", "/notifications/"+id, nil, bearer(tok)...); code != 404 {
		t.Fatalf("delete twice = %d, want 404", code)
	}
	if code, _ := e.do("POST", "/notifications/read-all", nil, bearer(tok)...); code != 200 {
		t.Fatalf("read-all = %d", code)
	}
	if code, _ := e.do("DELETE", "/notifications", nil, bearer(tok)...); code != 200 {
		t.Fatalf("delete-all = %d", code)
	}
	_, out = e.do("GET", "/notifications/history", nil, bearer(tok)...)
	if n := len(out["notifications"].([]any)); n != 0 {
		t.Fatalf("history after delete-all has %d items", n)
	}
}

func TestUserRoutesAuthenticationMessages(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		hdr  []string
		code int
		msg  string
	}{
		{nil, 401, "authorization header required"},
		{[]string{"Authorization", "Token abc"}, 401, "invalid authorization format, expected Bearer <token>"},
		{[]string{"Authorization", "Bearer  "}, 401, "invalid authorization format, expected Bearer <token>"},
		{bearer("not-a-jwt"), 401, "invalid or expired token"},
	} {
		code, out := e.do("GET", "/notifications/history", nil, tc.hdr...)
		if code != tc.code || out["error"] != tc.msg {
			t.Errorf("%v: %d %v, want %d %q", tc.hdr, code, out, tc.code, tc.msg)
		}
	}
	e.auth.down.Store(true)
	tok := e.addUser("ann", "t1", "user")
	if code, out := e.do("GET", "/notifications/history", nil, bearer(tok)...); code != 503 || out["error"] != "authentication service temporarily unavailable" {
		t.Fatalf("auth down = %d %v", code, out)
	}
}

func TestSendValidationAndJobAlert(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		body map[string]any
		msg  string
	}{
		{map[string]any{"tenant_id": "t1", "title": "", "body": "b"}, "title and body required"},
		{map[string]any{"title": "t", "body": "b"}, "tenant_id is required unless global is true"},
		{map[string]any{"tenant_id": "t1", "title": "t", "body": "b", "params": manyParams(17)}, "at most 16 params"},
	} {
		if code, out := e.do("POST", "/notifications/send", tc.body); code != 400 || out["error"] != tc.msg {
			t.Errorf("%v: %d %v, want %q", tc.body, code, out, tc.msg)
		}
	}
	if code, _ := e.do("POST", "/notifications/send", "not an object"); code != 400 {
		t.Errorf("bad JSON = %d, want 400", code)
	}

	tok := e.addUser("emp", "t1", "employee")
	s := e.stream(tok)
	s.next(t)
	code, out := e.do("POST", "/notifications/broadcast/job-alert", map[string]any{
		"tenant_id": "t1", "job_id": "j9", "employee_id": "emp", "service_name": "Plumbing", "description": "leak"})
	if code != 200 || out["message"] != "job alert broadcast sent" {
		t.Fatalf("job alert = %d %v", code, out)
	}
	if _, d := s.next(t); d["type"] != "job_alert" || d["job_id"] != "j9" {
		t.Fatalf("stream got %v", d)
	}
	// The stored copy is not exclusive to the one employee, and by-job lists it.
	_, out = e.do("GET", "/notifications/internal/by-job?job_id=j9", nil)
	list := out["notifications"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["title"] != "🆕 New Job Alert" {
		t.Fatalf("by-job = %v", out)
	}
	if _, has := list[0].(map[string]any)["user_id"]; has {
		t.Fatalf("job alert stored with a user_id: %v", list[0])
	}
	if code, _ := e.do("GET", "/notifications/internal/by-job", nil); code != 400 {
		t.Fatalf("by-job without id = %d", code)
	}
	if code, _ := e.do("POST", "/notifications/broadcast/job-alert", map[string]any{"tenant_id": "t1"}); code != 400 {
		t.Fatalf("job alert without job_id = %d", code)
	}
}

func manyParams(n int) map[string]string {
	m := map[string]string{}
	for i := range n {
		m[string(rune('a'+i))] = "v"
	}
	return m
}

func TestAdminSend(t *testing.T) {
	e := newEnv(t)
	e.auth.audience = []string{"u1", "u2"}
	s1 := e.stream(e.addUser("u1", "t1", "user"))
	s1.next(t)
	hdr := []string{"X-Reviewer-Token", reviewerTok}
	good := map[string]any{
		"reason": "maintenance window", "audience": map[string]any{"kind": "tenant", "tenant_id": "t1"},
		"title": map[string]string{"ar": "عنوان", "en": "Title"}, "body": map[string]string{"ar": "نص", "en": "Body"},
		"deep_link": "/orders/42", "idempotency_key": "k1",
	}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range good {
			m[kk] = vv
		}
		m[k] = v
		return m
	}

	if code, _ := e.do("POST", "/admin/notifications/send", good); code != 401 {
		t.Fatalf("no reviewer token = %d, want 401", code)
	}
	if code, _ := e.do("POST", "/admin/notifications/send", good, "X-Reviewer-Token", "bad"); code != 401 {
		t.Fatalf("bad reviewer token = %d, want 401", code)
	}
	for _, tc := range []struct {
		body map[string]any
		code string
	}{
		{with("reason", " "), "invalid_reason"},
		{with("title", map[string]string{"ar": "x"}), "invalid_title"},
		{with("body", map[string]string{"en": "x"}), "invalid_body"},
		{with("deep_link", "https://evil.example"), "invalid_deep_link"},
		{with("deep_link", "/orders/.."), "invalid_deep_link"},
		{with("audience", map[string]any{"kind": "planet"}), "invalid_audience"},
	} {
		if code, out := e.do("POST", "/admin/notifications/send", tc.body, hdr...); code != 400 || out["code"] != tc.code {
			t.Errorf("%s: %d %v", tc.code, code, out)
		}
	}
	if code, out := e.do("POST", "/admin/notifications/send", with("dry_run", true), hdr...); code != 200 || out["audience_size"] != float64(2) {
		t.Fatalf("dry run = %d %v", code, out)
	}
	// "everyone" needs the size confirmed.
	every := with("audience", map[string]any{"kind": "everyone"})
	if code, out := e.do("POST", "/admin/notifications/send", every, hdr...); code != 400 || out["code"] != "confirmation_required" || out["resolved_audience_size"] != float64(2) {
		t.Fatalf("unconfirmed everyone = %d %v", code, out)
	}

	code, out := e.do("POST", "/admin/notifications/send", good, hdr...)
	if code != 202 || out["status"] != "queued" || out["audience_size"] != float64(2) {
		t.Fatalf("send = %d %v", code, out)
	}
	job := out["job_id"].(string)
	name, d := s1.next(t)
	if name != "notification" || d["type"] != "admin_announcement" || d["event_type"] != "admin_announcement" {
		t.Fatalf("u1 got %s %v", name, d)
	}
	waitFor(t, func() bool {
		_, o := e.do("GET", "/admin/notifications/sends/"+job, nil, hdr...)
		return o["status"] == "done" && o["sent_count"] == float64(2)
	})
	// The same idempotency key replays the first job.
	if code, out := e.do("POST", "/notifications/admin/send", good, hdr...); code != 200 || out["job_id"] != job {
		t.Fatalf("replay = %d %v", code, out)
	}
	if code, out := e.do("GET", "/notifications/admin/sends", nil, hdr...); code != 200 || out["total"] != float64(1) {
		t.Fatalf("list = %d %v", code, out)
	}
	if code, _ := e.do("GET", "/admin/notifications/sends/missing", nil, hdr...); code != 404 {
		t.Fatalf("unknown job = %d, want 404", code)
	}
	// The send is in the audit trail served to auth-service.
	code, out = e.do("GET", "/notifications/internal/admin-audit?action=notification.send", nil)
	entries, _ := out["entries"].([]any)
	if code != 200 || len(entries) != 1 || entries[0].(map[string]any)["actor_id"] != "rev-1" {
		t.Fatalf("audit = %d %v", code, out)
	}
	if code, _ := e.do("GET", "/notifications/internal/admin-audit?limit=0", nil); code != 400 {
		t.Fatalf("audit with limit 0 = %d, want 400", code)
	}
}

func TestAdminSendLimitedPerReviewer(t *testing.T) {
	e := newEnv(t)
	e.auth.audience = []string{"u1"}
	body := map[string]any{
		"reason": "r", "audience": map[string]any{"kind": "user", "user_id": "u1"},
		"title": map[string]string{"ar": "ع", "en": "T"}, "body": map[string]string{"ar": "ن", "en": "B"},
	}
	hdr := []string{"X-Reviewer-Token", reviewerTok}
	for i := range 5 {
		if code, out := e.do("POST", "/admin/notifications/send", body, hdr...); code != 202 {
			t.Fatalf("send %d = %d %v", i, code, out)
		}
	}
	if code, out := e.do("POST", "/admin/notifications/send", body, hdr...); code != 429 || out["code"] != "rate_limit_exceeded" {
		t.Fatalf("6th send = %d %v", code, out)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 3s")
}

// Two instances share Redis in production; here one in-memory pub/sub.
func TestInstancesShareNotificationsWithoutDuplicates(t *testing.T) {
	ps := pubsub.NewMemory(pubsub.MemoryOptions{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := NewHub(context.Background(), ps, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewHub(context.Background(), ps, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	ca := &client{userID: "ann", tenantID: "t1", role: RoleClient, send: make(chan []byte, 8)}
	cb := &client{userID: "ann", tenantID: "t1", role: RoleClient, send: make(chan []byte, 8)}
	a.Register(ca)
	b.Register(cb)

	a.Broadcast(Notification{TenantID: "t1", Title: "x", Body: "y"})
	waitFor(t, func() bool { return len(cb.send) == 1 })
	time.Sleep(100 * time.Millisecond)
	if len(ca.send) != 1 || len(cb.send) != 1 {
		t.Fatalf("deliveries: origin %d, other %d, want 1 each", len(ca.send), len(cb.send))
	}

	// A publisher that sends the bare notification (no envelope) is still delivered.
	raw, _ := json.Marshal(Notification{ID: "n2", TenantID: "t1", Title: "bare", Body: "b"})
	if err := ps.Publish(context.Background(), "notify:tenant:t1", raw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(ca.send) == 2 && len(cb.send) == 2 })
}

func TestMatches(t *testing.T) {
	c := &client{userID: "ann", tenantID: "t1", role: RoleClient}
	for name, tc := range map[string]struct {
		n    Notification
		want bool
	}{
		"same tenant":             {Notification{TenantID: "t1"}, true},
		"other tenant":            {Notification{TenantID: "t2"}, false},
		"global":                  {Notification{TenantID: "t2", Global: true}, true},
		"recipient wins":          {Notification{TenantID: "t2", UserID: "ann"}, true},
		"other recipient":         {Notification{TenantID: "t1", UserID: "bob"}, false},
		"in user_ids":             {Notification{TenantID: "t2", UserIDs: []string{"bob", "ann"}}, true},
		"role matches":            {Notification{TenantID: "t1", Roles: []Role{RoleClient}}, true},
		"role mismatch":           {Notification{TenantID: "t1", Roles: []Role{RoleOwner}}, false},
		"role beats recipient":    {Notification{UserID: "ann", Roles: []Role{RoleOwner}}, false},
		"global but wrong role":   {Notification{Global: true, Roles: []Role{RoleEmployee}}, false},
		"recipient, client anon":  {Notification{UserID: "ann"}, true},
		"empty recipient not set": {Notification{TenantID: "t1", UserIDs: []string{}}, true},
	} {
		if got := tc.n.matches(c); got != tc.want {
			t.Errorf("%s: matches = %v, want %v", name, got, tc.want)
		}
	}
	if (Notification{}).matches(nil) {
		t.Error("nil client matched")
	}
}

type fakeDispatcher struct {
	mu    sync.Mutex
	sent  []map[string]string
	stale map[string]bool
}

func (f *fakeDispatcher) IsEnabled() bool { return true }
func (f *fakeDispatcher) SendPush(_ context.Context, token, title, body string, data map[string]string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, map[string]string{"token": token, "title": title, "body": body, "id": data["id"], "params": data["params"]})
	return f.stale[token], nil
}

func TestPushUsesLocaleTemplatesAndDropsStaleTokens(t *testing.T) {
	e := newEnv(t)
	e.addUser("ann", "t1", "user")
	e.auth.mu.Lock()
	e.auth.devices["ann"] = []map[string]string{
		{"token": "tok-ar", "locale": "ar"}, {"token": "tok-old", "locale": ""}, {"token": " ", "locale": "en"},
	}
	e.auth.mu.Unlock()
	authSvc, err := e.svc.Client("auth-service")
	if err != nil {
		t.Fatal(err)
	}
	disp := &fakeDispatcher{stale: map[string]bool{"tok-old": true}}
	p := NewPusher(disp, authSvc, slog.New(slog.NewTextHandler(io.Discard, nil)))

	p.send(Notification{ID: "n1", Type: "admin_announcement", TenantID: "t1", UserID: "ann", UserIDs: []string{"ann", ""},
		Title: "Title", Body: "Body", Params: map[string]string{
			"title_ar": "عنوان", "body_ar": "نص", "title_en": "Title", "body_en": "Body", "deep_link": "/plan", "note": "free text"}})

	if len(disp.sent) != 2 {
		t.Fatalf("pushes = %v, want 2 (blank token skipped, user listed once)", disp.sent)
	}
	if disp.sent[0]["title"] != "عنوان" || disp.sent[0]["token"] != "tok-ar" {
		t.Fatalf("arabic device got %v", disp.sent[0])
	}
	if disp.sent[1]["title"] != "Title" {
		t.Fatalf("device without a locale got %v", disp.sent[1])
	}
	if strings.Contains(disp.sent[0]["params"], "free text") || !strings.Contains(disp.sent[0]["params"], "/plan") {
		t.Fatalf("data params = %q: free text must stay out, deep_link in", disp.sent[0]["params"])
	}
	e.auth.mu.Lock()
	got := e.auth.unregister
	e.auth.mu.Unlock()
	if len(got) != 1 || got[0] != "tok-old" {
		t.Fatalf("unregistered tokens = %v, want [tok-old]", got)
	}

	// Without a recipient there is nothing to push.
	n := len(disp.sent)
	p.send(Notification{TenantID: "t1", Title: "t", Body: "b"})
	if len(disp.sent) != n {
		t.Fatal("pushed a notification without a recipient")
	}
}

func TestValidDeepLink(t *testing.T) {
	for link, want := range map[string]bool{
		"": true, "/orders/42": true, "/jobs/a.b:c": true, "/tickets": true, "/tickets/t-1": true,
		"/plan": true, "/subscriptions": true, "/kyc": true,
		"https://x.example": false, "//x.example": false, "javascript:alert(1)": false, "data:text/html,x": false, "vbscript:x": false, "JaVaScRiPt:x": false, "orders/1": false,
		"/orders/..": false, "/orders/a..b": false, "/tickets/..": false, "/admin": false, "/orders/": false,
	} {
		if got := validDeepLink(link); got != want {
			t.Errorf("validDeepLink(%q) = %v, want %v", link, got, want)
		}
	}
}

func TestLoadFCM(t *testing.T) {
	get := func(m map[string]string) *config.Env { return config.New(func(k string) string { return m[k] }) }
	if f := loadFCM(get(nil)); f.saJSON != "" || !strings.HasPrefix(f.status, "push disabled") {
		t.Errorf("empty = %+v", f)
	}
	if f := loadFCM(get(map[string]string{"FCM_ENDPOINT_URL": "https://relay.internal/push"})); f.endpoint == "" || !strings.Contains(f.status, "relay") {
		t.Errorf("relay = %+v", f)
	}
	if f := loadFCM(get(map[string]string{"FCM_SERVICE_ACCOUNT_JSON": "{nope"})); !strings.Contains(f.status, "not valid JSON") || f.saJSON != "" {
		t.Errorf("bad json = %+v", f)
	}
	if f := loadFCM(get(map[string]string{"FCM_SERVICE_ACCOUNT_JSON_B64": "!!!"})); !strings.Contains(f.status, "not valid base64") {
		t.Errorf("bad b64 = %+v", f)
	}
	key := `{"type":"service_account","project_id":"proj-1","client_email":"a@b.iam","private_key":"FAKE"}`
	f := loadFCM(get(map[string]string{"FCM_CREDENTIALS_JSON": key}))
	if f.projectID != "proj-1" || f.status != "push key loaded (project proj-1)" {
		t.Errorf("key = %+v", f)
	}
	if strings.Contains(f.status, "FAKE") {
		t.Error("status leaks key material")
	}
	// Every variable that can carry the key is read as a secret.
	for _, name := range []string{"FCM_SERVICE_ACCOUNT_JSON", "FCM_CREDENTIALS_JSON", "FCM_SERVICE_ACCOUNT_JSON_B64"} {
		env := get(map[string]string{name: key})
		loadFCM(env)
		if got := env.Redact("client: bad option " + key); strings.Contains(got, "FAKE") {
			t.Errorf("%s is not redacted: %s", name, got)
		}
	}
}

// TestCheckEnv: -check-env (service.New up to the first connection) refuses
// what start-up would refuse, and an unusable push key is not a refusal.
func TestCheckEnv(t *testing.T) {
	k, _ := jwt.GenerateSigningKey("check-env")
	for _, tt := range []struct {
		name, unset string
		set         map[string]string
		want        string // "" accepts
	}{
		{name: "complete"},
		{name: "no token keys", unset: "JWT_PUBLIC_KEYS", want: "JWT_PUBLIC_KEYS"},
		{name: "no auth-service", unset: "AUTH_SERVICE_URL", want: "AUTH_SERVICE_URL"},
		{name: "relative auth-service URL", set: map[string]string{"AUTH_SERVICE_URL": "auth:3002"}, want: "auth-service"},
		{name: "unusable push key", set: map[string]string{"FCM_SERVICE_ACCOUNT_JSON": "{nope"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": k.Public().String(), "AUTH_SERVICE_URL": "http://auth:3002"}
			for k, v := range tt.set {
				vars[k] = v
			}
			delete(vars, tt.unset)
			s, err := service.New("notification-service", append(serviceOptions(),
				service.WithGetenv(func(k string) string { return vars[k] }), service.WithRegistry(obs.NewRegistry()))...)
			if err == nil {
				defer s.Shutdown(context.Background())
				if _, err := s.Publish(context.Background(), "t", 1); !errors.Is(err, service.ErrNoBus) {
					t.Errorf("publish = %v, want ErrNoBus: the service uses no bus", err)
				}
			}
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New = %v, want an error naming %q", err, tt.want)
			}
		})
	}
}

// TestCallerCertificates pins who may call the internal and admin routes:
// each accepts only its saas-core callers' certificates, and api-gateway
// (whatever it forwards from the internet) reaches none of them.
func TestCallerCertificates(t *testing.T) {
	e := newEnv(t)
	call := func(method, path, caller string) int {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		}
		r := httptest.NewRequest(method, path, body)
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{caller}}}}}
		w := httptest.NewRecorder()
		e.srv.Config.Handler.ServeHTTP(w, r)
		return w.Code
	}
	callers := []string{"api-gateway", "gateway", "notification-service", "reviewer-console", "user-service", "auth-service", "chat-service"}
	routes := []struct {
		method, path string
		allowed      []string
	}{
		{"POST", "/notifications/send", []string{"auth-service", "user-service", "chat-service"}},
		{"POST", "/notifications/broadcast/job-alert", []string{"user-service"}},
		{"GET", "/notifications/internal/by-job", []string{"user-service"}},
		{"GET", "/notifications/internal/admin-audit", []string{"auth-service"}},
		{"POST", "/notifications/internal/account/erase", []string{"auth-service"}},
		{"POST", "/admin/notifications/send", []string{"reviewer-console"}},
		{"POST", "/notifications/admin/send", []string{"reviewer-console"}},
		{"GET", "/admin/notifications/sends", []string{"reviewer-console"}},
		{"GET", "/notifications/admin/sends/x", []string{"reviewer-console"}},
	}
	for _, rt := range routes {
		for _, caller := range callers {
			got := call(rt.method, rt.path, caller)
			if slices.Contains(rt.allowed, caller) {
				if got == http.StatusForbidden {
					t.Errorf("%s %s from %s: 403, want it let through", rt.method, rt.path, caller)
				}
				continue
			}
			if got != http.StatusForbidden {
				t.Errorf("%s %s from %s: %d, want 403", rt.method, rt.path, caller, got)
			}
		}
	}
}

func TestCleanRemovesLineBreaks(t *testing.T) {
	if got := clean("a\r\nb\nc"); got != "abc" {
		t.Errorf("clean = %q", got)
	}
}

// While auth-service is still the original service it only trusts internal
// callers that present X-Internal-Token: with LEGACY_INTERNAL_TOKEN set every
// call to it carries the token, and without it none does.
func TestLegacyInternalTokenIsSentToAuthService(t *testing.T) {
	const token = "legacy-internal-token-for-the-test-0123456789abcdef"
	seen := func(e *env) []string {
		e.auth.mu.Lock()
		defer e.auth.mu.Unlock()
		return append([]string(nil), e.auth.internalTokens...)
	}

	with := newEnvWith(t, map[string]string{"LEGACY_INTERNAL_TOKEN": token})
	tok := with.addUser("u1", "t1", "user")
	if code, _ := with.do("GET", "/notifications/history", nil, bearer(tok)...); code != 200 {
		t.Fatalf("history with the shim: %d", code)
	}
	calls := seen(with)
	if len(calls) == 0 {
		t.Fatal("auth-service was never called")
	}
	for _, got := range calls {
		if got != token {
			t.Fatalf("a call to auth-service carried X-Internal-Token %q, want the configured token", got)
		}
	}

	without := newEnv(t)
	tok = without.addUser("u1", "t1", "user")
	if code, _ := without.do("GET", "/notifications/history", nil, bearer(tok)...); code != 200 {
		t.Fatalf("history without the shim: %d", code)
	}
	for _, got := range seen(without) {
		if got != "" {
			t.Fatalf("no shim configured but X-Internal-Token %q was sent", got)
		}
	}
}

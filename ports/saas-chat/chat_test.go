package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/storage"
)

const (
	testSecret   = "0123456789abcdef0123456789abcdef"
	reviewerTok  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	managerTok   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	customTok    = "tok-custom"
	agentTok     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pngSignature = "\x89PNG\r\n\x1a\n"
)

// fakes stands in for auth-service, user-service and notification-service.
type fakes struct {
	mu            sync.Mutex
	inactive      map[string]bool // answered like auth-service does: 200 with is_active false
	missing       map[string]bool // 404
	owners        map[string]bool
	jobs          map[string]map[string]string
	authDown      atomic.Bool
	notifyStatus  atomic.Int32
	custom        []string // permissions of the custom role
	reviewerCalls atomic.Int32
	reviewerIP    atomic.Value // string: the client address sent with the last reviewer check
	notifications []map[string]any
}

func (f *fakes) auth(w http.ResponseWriter, r *http.Request) {
	if f.authDown.Load() {
		w.WriteHeader(503)
		return
	}
	switch r.URL.Path {
	case "/auth/user":
		id := r.URL.Query().Get("id")
		f.mu.Lock()
		inactive, missing, owner := f.inactive[id], f.missing[id], f.owners[id]
		f.mu.Unlock()
		if missing {
			w.WriteHeader(404)
			return
		}
		role := "customer"
		if owner {
			role = "owner"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "username": "name-" + id, "role": role, "is_active": !inactive})
	case "/auth/reviewer/verify":
		f.reviewerCalls.Add(1)
		f.reviewerIP.Store(r.Header.Get("X-Console-Client-IP"))
		switch r.Header.Get("X-Reviewer-Token") {
		case reviewerTok: // no role, as an auth-service without staff levels answers
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "rev-1", "name": "Rana"})
		case managerTok:
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "mgr-1", "name": "Mona", "role": "manager"})
		case customTok:
			f.mu.Lock()
			permissions := f.custom
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "tmp-1", "name": "Nour", "role": "custom", "permissions": permissions})
		default:
			w.WriteHeader(401)
		}
	case "/admin/staff":
		if r.Header.Get("X-Reviewer-Token") != managerTok {
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write([]byte(`{"staff":[{"id":"mgr-1","name":"Mona","role":"manager"},{"id":"rev-1","name":"Rana","role":"support"},{"id":"tmp-1","name":"Nour","role":"custom","permissions":["jobs.view"]}]}`))
	}
}

func (f *fakes) users(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	job, ok := f.jobs[r.URL.Query().Get("id")]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(404)
		return
	}
	_ = json.NewEncoder(w).Encode(job)
}

func (f *fakes) notify(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.notifications = append(f.notifications, body)
	f.mu.Unlock()
	if st := f.notifyStatus.Load(); st != 0 {
		w.WriteHeader(int(st))
		return
	}
	w.WriteHeader(200)
}

type env struct {
	t     *testing.T
	h     http.Handler
	srv   *httptest.Server
	store *memStore
	f     *fakes
	jwt   *jwt.Manager
}

func newEnv(t *testing.T) *env { return newEnvLimits(t, nil) }

// newEnvLimits is newEnv with another limiter store (nil keeps the default).
func newEnvLimits(t *testing.T, limits ratelimit.Store) *env { return newEnvWith(t, limits, nil) }

// newEnvFiles is newEnv with another attachment storage.
func newEnvFiles(t *testing.T, files storage.Storage) *env { return newEnvWith(t, nil, files) }

func newEnvWith(t *testing.T, limits ratelimit.Store, files storage.Storage) *env {
	t.Helper()
	f := &fakes{inactive: map[string]bool{}, missing: map[string]bool{}, owners: map[string]bool{}, jobs: map[string]map[string]string{}}
	authSrv := httptest.NewServer(http.HandlerFunc(f.auth))
	userSrv := httptest.NewServer(http.HandlerFunc(f.users))
	notifySrv := httptest.NewServer(http.HandlerFunc(f.notify))
	t.Cleanup(func() { authSrv.Close(); userSrv.Close(); notifySrv.Close() })
	k, _ := jwt.GenerateSigningKey("chat-test")
	sk, _ := jwt.NewSigningKeys(k)
	vars := map[string]string{
		"APP_ENV": "test", "ATTACHMENT_SIGNING_SECRET": testSecret, "JWT_PUBLIC_KEYS": sk.Public()[0].String(),
		"AUTH_SERVICE_URL": authSrv.URL, "USER_SERVICE_URL": userSrv.URL, "NOTIFICATION_SERVICE_URL": notifySrv.URL,
		"ALLOWED_ORIGIN": "https://console.example.com",
	}
	s, err := service.New("chat-service", service.WithGetenv(func(k string) string { return vars[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if files == nil {
		if files, err = storage.NewLocalStorage(t.TempDir(), "", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if limits != nil {
		s.Limits = limits
	}
	st := newMemStore()
	st.addAgent("agent-1", agentTok)
	if err := wire(s, loadSettings(s.Env, s.Config.Dev), deps{store: st, files: files}); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	m, _ := jwt.New(jwt.Options{Keys: sk, Dev: true})
	return &env{t: t, h: h, srv: srv, store: st, f: f, jwt: m}
}

func (e *env) token(userID string) string {
	tok, err := e.jwt.Issue(jwt.Subject{UserID: userID, Email: userID + "@example.com"})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) do(method, path string, body any, hdr ...string) (int, map[string]any, http.Header) {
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
	return resp.StatusCode, out, resp.Header
}

func (e *env) dial(hdr http.Header, sub ...string) (*websocket.Conn, *http.Response, error) {
	d := websocket.Dialer{Subprotocols: sub}
	return d.Dial("ws"+strings.TrimPrefix(e.srv.URL, "http")+"/chat/ws", hdr)
}

func bearer(tok string) http.Header { return http.Header{"Authorization": {"Bearer " + tok}} }

func readFrame(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("frame %q: %v", raw, err)
	}
	return m
}

func sendFrame(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	if err := c.WriteJSON(v); err != nil {
		t.Fatal(err)
	}
}

func TestJobChatEndToEnd(t *testing.T) {
	e := newEnv(t)
	e.f.jobs["j1"] = map[string]string{"owner_id": "owner", "user_id": "cust", "employee_id": "courier", "status": "in_progress"}

	cust, _, err := e.dial(bearer(e.token("cust")))
	if err != nil {
		t.Fatal(err)
	}
	defer cust.Close()
	courier, _, err := e.dial(bearer(e.token("courier")))
	if err != nil {
		t.Fatal(err)
	}
	defer courier.Close()
	stranger, _, err := e.dial(bearer(e.token("stranger")))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()

	for _, c := range []*websocket.Conn{cust, courier} {
		sendFrame(t, c, map[string]string{"action": "subscribe", "channel": "job:j1"})
		if f := readFrame(t, c); f["type"] != "subscribed" {
			t.Fatalf("subscribe: %v", f)
		}
	}
	sendFrame(t, stranger, map[string]string{"action": "subscribe", "channel": "job:j1"})
	if f := readFrame(t, stranger); f["type"] != "error" || f["error"] != "not authorized for this channel" {
		t.Fatalf("stranger subscribe: %v", f)
	}
	sendFrame(t, stranger, map[string]string{"action": "message", "channel": "job:j1", "content": "spam"})
	if f := readFrame(t, stranger); f["type"] != "error" {
		t.Fatalf("stranger message: %v", f)
	}

	sendFrame(t, cust, map[string]string{"action": "message", "channel": "job:j1", "content": "where are you?"})
	for _, c := range []*websocket.Conn{cust, courier} {
		f := readFrame(t, c)
		if f["content"] != "where are you?" || f["sender_id"] != "cust" || f["sender_username"] != "name-cust" || f["id"] == nil {
			t.Fatalf("delivered: %v", f)
		}
	}

	// History: members only, oldest first, never the stranger's spam.
	st, _, _ := e.do("GET", "/chat/history?channel=job:j1", nil, "Authorization", "Bearer "+e.token("stranger"))
	if st != 403 {
		t.Fatalf("stranger history: %d", st)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/chat/history?channel=job:j1", nil)
	req.Header.Set("Authorization", "Bearer "+e.token("courier"))
	resp, _ := http.DefaultClient.Do(req)
	var hist []Message
	_ = json.NewDecoder(resp.Body).Decode(&hist)
	resp.Body.Close()
	if len(hist) != 1 || hist[0].Content != "where are you?" {
		t.Fatalf("history: %+v", hist)
	}

	// Courier location fan-out. In dev (no TLS) an unnamed caller passes;
	// which certificates may call is pinned by TestCallerCertificates.
	if st, _, _ := e.do("POST", "/chat/internal/broadcast-location", map[string]any{"channel": "job:j1", "latitude": 30.0, "longitude": 31.2, "employee_id": "courier"}); st != 200 {
		t.Fatalf("location from an unnamed caller in dev: %d", st)
	}
	if st, _, _ := e.do("POST", "/chat/internal/broadcast-location", map[string]any{"channel": "user:x", "latitude": 1, "longitude": 1, "employee_id": "c"}); st != 400 {
		t.Fatalf("bad channel: %d", st)
	}
	if st, _, _ := e.do("POST", "/chat/internal/broadcast-location", map[string]any{"channel": "job:j1", "latitude": 91, "longitude": 1, "employee_id": "c"}); st != 400 {
		t.Fatalf("bad latitude: %d", st)
	}
	if st, _, _ := e.do("POST", "/chat/internal/broadcast-location", map[string]any{"channel": "job:j1", "latitude": 30.0, "longitude": 31.2, "employee_id": "courier"}); st != 200 {
		t.Fatalf("location: %d", st)
	}
	if f := readFrame(t, cust); f["type"] != "location_update" || f["latitude"] != 30.0 {
		t.Fatalf("location frame: %v", f)
	}
}

func TestSocketAuthentication(t *testing.T) {
	e := newEnv(t)
	if _, resp, err := e.dial(nil); err == nil || resp.StatusCode != 401 {
		t.Fatalf("no token: %v", resp)
	}
	if _, resp, err := e.dial(bearer("not.a.jwt")); err == nil || resp.StatusCode != 403 {
		t.Fatalf("bad jwt: %v", resp)
	}
	e.f.inactive["ghost"] = true
	if _, resp, err := e.dial(bearer(e.token("ghost"))); err == nil || resp.StatusCode != 403 {
		t.Fatalf("inactive user: %v", resp)
	}
	if st, body, _ := e.do("GET", "/chat/tickets/mine", nil, "Authorization", "Bearer "+e.token("ghost")); st != 403 && st != 401 {
		t.Fatalf("inactive user on tickets: %d %v", st, body)
	}
	e.f.missing["nobody"] = true
	if _, resp, err := e.dial(bearer(e.token("nobody"))); err == nil || resp.StatusCode != 403 {
		t.Fatalf("unknown user: %v", resp)
	}
	e.f.authDown.Store(true)
	if _, resp, err := e.dial(bearer(e.token("someone"))); err == nil || resp.StatusCode != 503 {
		t.Fatalf("auth-service down: %v", resp)
	}
	e.f.authDown.Store(false)

	// Users never trigger a reviewer lookup.
	before := e.f.reviewerCalls.Load()
	c, _, err := e.dial(bearer(e.token("alice")))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if e.f.reviewerCalls.Load() != before {
		t.Fatal("a user token caused a reviewer lookup")
	}

	// Browser console: reviewer token in the subprotocol, from an allowed origin.
	hdr := http.Header{"Origin": {"https://console.example.com"}}
	rc, resp, err := e.dial(hdr, consoleSubprotocol, reviewerTok)
	if err != nil {
		t.Fatalf("console subprotocol: %v", err)
	}
	if resp.Header.Get("Sec-WebSocket-Protocol") != consoleSubprotocol {
		t.Fatalf("negotiated %q", resp.Header.Get("Sec-WebSocket-Protocol"))
	}
	rc.Close()
	if _, _, err := e.dial(http.Header{"Origin": {"https://evil.example"}}, consoleSubprotocol, reviewerTok); err == nil {
		t.Fatal("foreign origin must be refused")
	}

	// Support agents authenticate with their opaque token.
	ac, _, err := e.dial(http.Header{"X-Agent-Token": {agentTok}})
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	ac.Close()
}

func TestTicketLifecycle(t *testing.T) {
	e := newEnv(t)
	cust := e.token("cust")
	if st, _, _ := e.do("POST", "/chat/tickets", map[string]string{"context_id": "bad\x00id"}, "Authorization", "Bearer "+cust); st != 400 {
		t.Fatalf("bad context: %d", st)
	}
	st, tk, _ := e.do("POST", "/chat/tickets", map[string]string{"context_id": "job:j1"}, "Authorization", "Bearer "+cust)
	if st != 201 || tk["status"] != "pending" || tk["customer_id"] != "cust" {
		t.Fatalf("create: %d %v", st, tk)
	}
	id := tk["ticket_id"].(string)
	if st, _, _ := e.do("POST", "/chat/tickets", map[string]string{}, "Authorization", "Bearer "+reviewerTok); st != 403 {
		t.Fatalf("ticket creation with a non-user token: %d", st)
	}

	for _, path := range []string{"/chat/tickets/mine", "/tickets/mine"} {
		st, mine, _ := e.do("GET", path, nil, "Authorization", "Bearer "+cust)
		if st != 200 || mine["total"].(float64) != 1 {
			t.Fatalf("%s: %d %v", path, st, mine)
		}
	}

	admin := []string{"X-Reviewer-Token", reviewerTok}
	if st, _, _ := e.do("GET", "/chat/admin/tickets", nil, "X-Reviewer-Token", reviewerTok); st != 200 {
		t.Fatalf("admin from an unnamed caller in dev: %d", st)
	}
	if st, _, _ := e.do("GET", "/chat/admin/tickets", nil, "X-Reviewer-Token", "wrong"); st != 401 {
		t.Fatalf("admin with a bad reviewer token: %d", st)
	}
	if st, list, _ := e.do("GET", "/admin/tickets?status=pending", nil, admin...); st != 200 || list["total"].(float64) != 1 {
		t.Fatalf("admin list: %d %v", st, list)
	}

	// The customer watches the ticket channel while staff act on it.
	ws, _, err := e.dial(bearer(cust))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	sendFrame(t, ws, map[string]string{"action": "subscribe", "channel": "ticket:" + id})
	readFrame(t, ws)

	st, acc, _ := e.do("POST", "/chat/admin/tickets/accept", map[string]string{"ticket_id": id}, admin...)
	if st != 200 || acc["customer_notified"] != true || acc["ticket"].(map[string]any)["assigned_reviewer"] != "rev-1" {
		t.Fatalf("accept: %d %v", st, acc)
	}
	if f := readFrame(t, ws); f["type"] != "system" || f["sender_username"] != "Support Team" {
		t.Fatalf("accept message: %v", f)
	}
	if st, _, _ := e.do("POST", "/chat/admin/tickets/accept", map[string]string{"ticket_id": id}, admin...); st != 409 {
		t.Fatalf("second accept: %d", st)
	}
	if st, _, _ := e.do("POST", "/chat/admin/tickets/accept", map[string]string{"ticket_id": "tkt-nope"}, admin...); st != 404 {
		t.Fatalf("accept missing: %d", st)
	}

	// The assigned reviewer now writes in the channel as "Support Team".
	rc, _, err := e.dial(http.Header{"X-Reviewer-Token": {reviewerTok}})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	sendFrame(t, rc, map[string]string{"action": "message", "channel": "ticket:" + id, "content": "hello, how can I help?"})
	if f := readFrame(t, ws); f["sender_username"] != "Support Team" || f["sender_id"] != "rev-1" {
		t.Fatalf("staff message: %v", f)
	}

	if st, _, _ := e.do("POST", "/chat/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": " "}, admin...); st != 400 {
		t.Fatalf("empty note: %d", st)
	}
	e.f.notifyStatus.Store(503)
	st, res, _ := e.do("POST", "/chat/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": "refunded"}, admin...)
	if st != 200 || res["customer_notified"] != false || res["notify_error"] != "notification-service returned status 503" {
		t.Fatalf("resolve with notification outage: %d %v", st, res)
	}
	if f := readFrame(t, ws); f["type"] != "ticket_resolution" || f["content"] != "Ticket resolved: refunded" {
		t.Fatalf("resolution message: %v", f)
	}
	if st, _, _ := e.do("POST", "/chat/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": "again"}, admin...); st != 409 {
		t.Fatalf("second resolve: %d", st)
	}

	e.f.mu.Lock()
	first := e.f.notifications[0]
	e.f.mu.Unlock()
	if first["type"] != "ticket_assigned" || first["user_id"] != "cust" || first["params"].(map[string]any)["agent_name"] != "Rana" {
		t.Fatalf("accept notification: %v", first)
	}

	st, audit, _ := e.do("GET", "/chat/internal/admin-audit?actor_id=rev-1", nil)
	if st != 200 || audit["total"].(float64) != 2 {
		t.Fatalf("audit: %d %v", st, audit)
	}
	if st, _, _ := e.do("GET", "/chat/internal/admin-audit?from=yesterday", nil); st != 400 {
		t.Fatalf("bad audit filter: %d", st)
	}
	if st, stats, _ := e.do("GET", "/chat/internal/overview-stats", nil); st != 200 || stats["open_tickets"].(float64) != 0 {
		t.Fatalf("stats: %d %v", st, stats)
	}
	if _, stats, _ := e.do("GET", "/chat/internal/overview-stats", nil); stats["tickets_7d"].(float64) != 1 {
		t.Fatalf("overview without the trends: %v", stats)
	}
	// The counts do not depend on the trends.
	e.store.mu.Lock()
	e.store.trendsErr = errors.New("slow database")
	e.store.mu.Unlock()
	st, stats, _ := e.do("GET", "/chat/internal/overview-stats", nil)
	if _, found := stats["tickets_7d"]; st != 200 || found || stats["open_tickets"].(float64) != 0 {
		t.Fatalf("overview with failing trends: %d %v", st, stats)
	}
}

func upload(e *env, path, token, filename string, content []byte) (int, map[string]any) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", filename)
	_, _ = fw.Write(content)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.srv.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// Support resolves its own tickets only; a manager resolves any ticket.
func TestTicketResolveByStaffLevel(t *testing.T) {
	e := newEnv(t)
	support := []string{"X-Reviewer-Token", reviewerTok}
	manager := []string{"X-Reviewer-Token", managerTok}
	resolve := func(id string, as []string) (int, map[string]any) {
		st, body, _ := e.do("POST", "/chat/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": "done"}, as...)
		return st, body
	}
	// newTicket opens a ticket and has acceptedBy take it, unless that is nil.
	newTicket := func(cust string, acceptedBy []string) string {
		t.Helper()
		st, tk, _ := e.do("POST", "/chat/tickets", map[string]string{}, "Authorization", "Bearer "+e.token(cust))
		if st != 201 {
			t.Fatalf("create: %d %v", st, tk)
		}
		id := tk["ticket_id"].(string)
		if acceptedBy != nil {
			if st, body, _ := e.do("POST", "/chat/admin/tickets/accept", map[string]string{"ticket_id": id}, acceptedBy...); st != 200 {
				t.Fatalf("accept: %d %v", st, body)
			}
		}
		return id
	}

	managers := newTicket("c1", manager)
	for name, id := range map[string]string{"another reviewer's": managers, "a pending": newTicket("c2", nil)} {
		st, body := resolve(id, support)
		if st != 403 || body["code"] != "insufficient_role" || body["required_role"] != "manager" {
			t.Fatalf("support resolves %s ticket: %d %v", name, st, body)
		}
	}
	if st, body := resolve("tkt-nope", support); st != 404 {
		t.Fatalf("support resolves a missing ticket: %d %v", st, body)
	}
	if st, body := resolve(newTicket("c3", support), support); st != 200 {
		t.Fatalf("support resolves its own ticket: %d %v", st, body)
	}
	if st, body := resolve(newTicket("c4", support), manager); st != 200 {
		t.Fatalf("manager resolves support's ticket: %d %v", st, body)
	}
	if st, _ := resolve(managers, manager); st != 200 {
		t.Fatalf("manager resolves after support was refused: %d", st)
	}

	for query, want := range map[string]float64{"actor_id=rev-1": 3, "actor_id=mgr-1": 3, "actor_id=rev-1&actor_id=mgr-1": 6, "actor_id=": 6} {
		if st, audit, _ := e.do("GET", "/chat/internal/admin-audit?"+query, nil); st != 200 || audit["total"].(float64) != want {
			t.Fatalf("audit %s: %d %v, want %v records", query, st, audit["total"], want)
		}
	}
}

// A manager moves a ticket to a colleague: the previous assignee's socket
// closes and cannot join the ticket again, and only managers may do it.
func TestTicketTransfer(t *testing.T) {
	e := newEnv(t)
	st, tk, _ := e.do("POST", "/chat/tickets", map[string]string{}, "Authorization", "Bearer "+e.token("cust"))
	if st != 201 {
		t.Fatalf("create: %d %v", st, tk)
	}
	id := tk["ticket_id"].(string)
	transfer := func(token, ticketID, to, reason string, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		st, body, _ := e.do("POST", "/admin/tickets/transfer",
			map[string]string{"ticket_id": ticketID, "assignee_id": to, "reason": reason}, "X-Reviewer-Token", token)
		if code, _ := body["code"].(string); st != wantStatus || code != wantCode {
			t.Fatalf("transfer %s to %q: %d %v, want %d %s", ticketID, to, st, body, wantStatus, wantCode)
		}
		return body
	}
	transfer(reviewerTok, id, "rev-1", "r", 403, "insufficient_role")
	transfer(managerTok, "", "rev-1", "r", 400, "invalid_ticket")
	transfer(managerTok, id, "rev-1", " ", 400, "invalid_reason")
	transfer(managerTok, id, "gone", "r", 400, "invalid_assignee")
	transfer(managerTok, id, "", "r", 400, "invalid_assignee")
	transfer(managerTok, id, "tmp-1", "r", 400, "invalid_assignee") // their role does not answer tickets
	transfer(managerTok, "tkt-nope", "rev-1", "r", 404, "not_found")

	// A waiting ticket goes to rev-1, who opens its chat.
	transfer(managerTok, id, "rev-1", "knows the client", 200, "")
	transfer(managerTok, id, "rev-1", "again", 409, "same_assignee")
	subscribe := map[string]string{"action": "subscribe", "channel": "ticket:" + id}
	old, _, err := e.dial(http.Header{"X-Reviewer-Token": {reviewerTok}})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	sendFrame(t, old, subscribe)
	if f := readFrame(t, old); f["type"] == "error" {
		t.Fatalf("the assignee joins: %v", f)
	}

	body := transfer(managerTok, id, "mgr-1", "rev-1 is off", 200, "")
	if to, _ := body["assignee"].(map[string]any); to["name"] != "Mona" {
		t.Fatalf("assignee: %v", body)
	}
	_ = old.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := old.ReadMessage(); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("the previous assignee's socket is still open")
			}
			break
		}
	}
	again, _, err := e.dial(http.Header{"X-Reviewer-Token": {reviewerTok}})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	sendFrame(t, again, subscribe)
	if f := readFrame(t, again); f["type"] != "error" {
		t.Fatalf("the previous assignee joins again: %v", f)
	}

	e.f.authDown.Store(true)
	if st, _, _ := e.do("POST", "/admin/tickets/transfer", map[string]string{"ticket_id": id, "assignee_id": "rev-1", "reason": "r"}, "X-Reviewer-Token", managerTok); st != 503 {
		t.Fatalf("auth-service down: %d", st)
	}
	e.f.authDown.Store(false)

	if st, body, _ := e.do("POST", "/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": "done"}, "X-Reviewer-Token", managerTok); st != 200 {
		t.Fatalf("resolve: %d %v", st, body)
	}
	transfer(managerTok, id, "rev-1", "r", 409, "already_resolved")
	if st, audit, _ := e.do("GET", "/chat/internal/admin-audit?action=ticket.transfer", nil); st != 200 || audit["total"].(float64) != 2 {
		t.Fatalf("audit: %d %v", st, audit)
	}
}

// A custom console role does with tickets just what is in it.
func TestTicketsByCustomRole(t *testing.T) {
	e := newEnv(t)
	as := []string{"X-Reviewer-Token", customTok}
	st, tk, _ := e.do("POST", "/chat/tickets", map[string]string{}, "Authorization", "Bearer "+e.token("cust"))
	if st != 201 {
		t.Fatalf("create: %d %v", st, tk)
	}
	id := tk["ticket_id"].(string)
	// check gives the role permissions and calls everything it may not do.
	check := func(permissions []string, refused ...string) {
		t.Helper()
		e.f.mu.Lock()
		e.f.custom = permissions
		e.f.mu.Unlock()
		for _, route := range refused {
			method, path, _ := strings.Cut(route, " ")
			st, body, _ := e.do(method, path, map[string]string{"ticket_id": id, "resolution_note": "n", "assignee_id": "rev-1", "reason": "r"}, as...)
			if st != 403 || body["code"] != "insufficient_role" {
				t.Errorf("%s with %v: %d %v", route, permissions, st, body)
			}
		}
	}
	const list, accept, resolve, transfer = "GET /chat/admin/tickets", "POST /chat/admin/tickets/accept", "POST /chat/admin/tickets/resolve", "POST /admin/tickets/transfer"

	check([]string{"jobs.view"}, list, accept, resolve, transfer)
	check([]string{"tickets.view"}, accept, resolve, transfer)
	if st, body, _ := e.do("GET", "/chat/admin/tickets", nil, as...); st != 200 {
		t.Errorf("list with tickets.view: %d %v", st, body)
	}
	if c, _, err := e.dial(http.Header{"X-Reviewer-Token": {customTok}}); err == nil {
		c.Close()
		t.Error("joined the chat without tickets.reply")
	}

	check([]string{"tickets.view", "tickets.reply"}, transfer, resolve) // not theirs yet
	if st, body, _ := e.do("POST", "/chat/admin/tickets/accept", map[string]string{"ticket_id": id}, as...); st != 200 {
		t.Errorf("accept with tickets.reply: %d %v", st, body)
	}
	c, _, err := e.dial(http.Header{"X-Reviewer-Token": {customTok}})
	if err != nil {
		t.Fatalf("join the chat with tickets.reply: %v", err)
	}
	c.Close()
	if st, body, _ := e.do("POST", "/chat/admin/tickets/resolve", map[string]string{"ticket_id": id, "resolution_note": "n"}, as...); st != 200 {
		t.Errorf("resolve their own with tickets.reply: %d %v", st, body)
	}
}

func TestAttachments(t *testing.T) {
	e := newEnv(t)
	cust := e.token("cust")
	_, tk, _ := e.do("POST", "/chat/tickets", map[string]string{}, "Authorization", "Bearer "+cust)
	id := tk["ticket_id"].(string)
	png := append([]byte(pngSignature), bytes.Repeat([]byte{0}, 64)...)

	if st, _ := upload(e, "/chat/tickets/"+id+"/attachment", e.token("stranger"), "x.png", png); st != 404 {
		t.Fatalf("stranger upload: %d (want 404, the ticket is not theirs)", st)
	}
	if st, _ := upload(e, "/chat/tickets/"+id+"/attachment", cust, "x.exe", []byte("MZ\x90\x00 not an image")); st != 400 {
		t.Fatalf("unsupported type: %d", st)
	}
	st, msg := upload(e, "/tickets/"+id+"/attachment", cust, `../evil"; name=x.png`, png)
	if st != 200 || msg["type"] != "attachment" || msg["attachment_type"] != "image/png" {
		t.Fatalf("upload: %d %v", st, msg)
	}
	if strings.Contains(msg["attachment_name"].(string), "/") {
		t.Fatalf("name keeps path: %v", msg["attachment_name"])
	}
	link := msg["attachment_url"].(string)
	u, _ := url.Parse(link)
	if u.Path != "/api/v1/chat/attachments/view" {
		t.Fatalf("link path: %s", u.Path)
	}
	view := "/chat/attachments/view?" + u.RawQuery

	// The bare link works for the user it was issued to.
	req, _ := http.NewRequest("GET", e.srv.URL+view, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, png) || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("view: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	// The hostile file name round-trips as one quoted parameter, nothing injected.
	disp, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if err != nil || disp != "inline" || len(params) != 1 || params["filename"] != msg["attachment_name"] {
		t.Fatalf("Content-Disposition %q: %v %v", resp.Header.Get("Content-Disposition"), params, err)
	}
	// A stranger presenting their own credentials with the link is refused.
	if st, _, _ := e.do("GET", view, nil, "Authorization", "Bearer "+e.token("stranger")); st != 403 {
		t.Fatalf("stranger view: %d", st)
	}
	// A tampered link is refused.
	if st, _, _ := e.do("GET", view+"x", nil); st != 403 {
		t.Fatalf("tampered link: %d", st)
	}
}

// TestReviewerTokenIsNotAUserToken: an agent token never authenticates a
// customer route (saas-core answers 401 on /tickets/mine for any non-user token).
func TestReviewerTokenIsNotAUserToken(t *testing.T) {
	e := newEnv(t)
	if st, _, _ := e.do("GET", "/chat/tickets/mine", nil, "Authorization", "Bearer "+agentTok); st != 401 {
		t.Fatalf("agent token on a customer route: %d", st)
	}
}

// TestTicketBadTokenStatus pins the saas-core contract for a rejected user
// token: POST /chat/tickets answers 403 and GET /chat/tickets/mine answers 401
// (both with an "error" field), while a missing token is 401 on both.
func TestTicketBadTokenStatus(t *testing.T) {
	e := newEnv(t)
	forged := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl"
	cases := []struct {
		method, path, token string
		want                int
	}{
		{"POST", "/chat/tickets", forged, http.StatusForbidden},
		{"POST", "/chat/tickets", "not-a-jwt", http.StatusForbidden},
		{"GET", "/chat/tickets/mine", forged, http.StatusUnauthorized},
		{"GET", "/tickets/mine", forged, http.StatusUnauthorized},
		{"POST", "/chat/tickets", "", http.StatusUnauthorized},
		{"GET", "/chat/tickets/mine", "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		var hdr []string
		if c.token != "" {
			hdr = []string{"Authorization", "Bearer " + c.token}
		}
		st, body, _ := e.do(c.method, c.path, map[string]string{"context_id": "job-1"}, hdr...)
		if st != c.want {
			t.Errorf("%s %s token=%q: got %d, want %d", c.method, c.path, c.token, st, c.want)
		}
		if _, ok := body["error"]; !ok {
			t.Errorf("%s %s: no error field in %v", c.method, c.path, body)
		}
	}
}

// TestCallerCertificates pins who may call the admin and internal routes:
// each route accepts only its saas-core caller's certificate, and
// api-gateway (whatever it forwards from the internet) reaches none of them.
// The request carries a verified certificate as the TLS listener would
// present it; outside dev an unnamed caller is refused before this (kit).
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
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	routes := []struct {
		method, path, allowed string
	}{
		{"GET", "/chat/admin/tickets", "reviewer-console"},
		{"GET", "/admin/tickets", "reviewer-console"},
		{"POST", "/chat/admin/tickets/accept", "reviewer-console"},
		{"POST", "/chat/admin/tickets/resolve", "reviewer-console"},
		{"POST", "/chat/internal/broadcast-location", "user-service"},
		{"GET", "/chat/internal/overview-stats", "user-service"},
		{"GET", "/chat/internal/admin-audit", "auth-service"},
		{"POST", "/chat/internal/account/erase", "auth-service"},
	}
	for _, rt := range routes {
		for _, caller := range []string{"api-gateway", "gateway", "chat-service", "notification-service", "reviewer-console", "user-service", "auth-service"} {
			got := call(rt.method, rt.path, caller)
			if caller == rt.allowed {
				if got == http.StatusForbidden || got == http.StatusUnauthorized && rt.allowed != "reviewer-console" {
					t.Errorf("%s %s from %s: %d, want it let through", rt.method, rt.path, caller, got)
				}
				continue
			}
			if got != http.StatusForbidden {
				t.Errorf("%s %s from %s: %d, want 403", rt.method, rt.path, caller, got)
			}
		}
	}
}

// TestCheckEnv: -check-env (service.New up to the first connection) refuses
// what start-up would refuse.
func TestCheckEnv(t *testing.T) {
	k, _ := jwt.GenerateSigningKey("check-env")
	for _, tt := range []struct {
		name, unset string
		set         map[string]string
		want        string // "" accepts
	}{
		{name: "complete"},
		{name: "signing secret under its old name", unset: "ATTACHMENT_SIGNING_SECRET", set: map[string]string{"DOCUMENT_SIGNING_SECRET": testSecret}},
		{name: "no signing secret", unset: "ATTACHMENT_SIGNING_SECRET", want: "ATTACHMENT_SIGNING_SECRET"},
		{name: "no token keys", unset: "JWT_PUBLIC_KEYS", want: "JWT_PUBLIC_KEYS"},
		{name: "no auth-service", unset: "AUTH_SERVICE_URL", want: "AUTH_SERVICE_URL"},
		{name: "no user-service", unset: "USER_SERVICE_URL", want: "USER_SERVICE_URL"},
		{name: "no notification-service", unset: "NOTIFICATION_SERVICE_URL", want: "NOTIFICATION_SERVICE_URL"},
		{name: "relative user-service URL", set: map[string]string{"USER_SERVICE_URL": "users:3003"}, want: "user-service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{
				"APP_ENV": "test", "ATTACHMENT_SIGNING_SECRET": testSecret, "JWT_PUBLIC_KEYS": k.Public().String(),
				"AUTH_SERVICE_URL": "http://auth:3002", "USER_SERVICE_URL": "http://users:3003", "NOTIFICATION_SERVICE_URL": "http://notify:3004",
			}
			for k, v := range tt.set {
				vars[k] = v
			}
			delete(vars, tt.unset)
			s, err := service.New("chat-service", append(serviceOptions(),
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

// TestEncryptionKeyRules: outside dev the attachment key must be set, well
// formed and not the published one; dev accepts all of them. Neither variable
// reaches an error or a redacted line.
func TestEncryptionKeyRules(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	for _, tt := range []struct {
		name, key string
		ok        bool
	}{
		{"unset", "", false},
		{"unique key", good, true},
		{"key ring", "k2:" + good + ",k1:" + strings.Repeat("ab", 32), true},
		{"published key", devEncryptionKey, false},
		{"published key in upper case", strings.ToUpper(devEncryptionKey), false},
		{"published key in a ring", "k2:" + good + ", k1:" + devEncryptionKey, false},
		{"too short", "0123", false},
		{"not hex", strings.Repeat("z", 64), false},
	} {
		for _, name := range []string{"ATTACHMENT_ENCRYPTION_KEY", "DOCUMENT_ENCRYPTION_KEY"} {
			load := func(appEnv string) (*config.Env, error) {
				vars := map[string]string{"APP_ENV": appEnv, "ATTACHMENT_SIGNING_SECRET": testSecret, name: tt.key}
				env := config.New(func(k string) string { return vars[k] })
				loadSettings(env, env.Dev())
				return env, env.Err()
			}
			env, err := load("production")
			if (err == nil) != tt.ok {
				t.Errorf("%s in %s: %v, want accepted=%v", tt.name, name, err, tt.ok)
			}
			if tt.key != "" && (err != nil && strings.Contains(err.Error(), tt.key) || strings.Contains(env.Redact("key="+tt.key), tt.key)) {
				t.Errorf("%s in %s: the key is printed", tt.name, name)
			}
			if _, err := load("test"); err != nil {
				t.Errorf("%s in %s: refused in dev: %v", tt.name, name, err)
			}
		}
	}
}

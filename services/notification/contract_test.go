package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/services/internal/openapi"
)

// coveredElsewhere lists documented responses that need a production
// certificate setup this harness (APP_ENV=test, plain HTTP) cannot produce.
// Each names the test that proves it.
var coveredElsewhere = map[string]string{
	"POST /internal/notifications 401": "kit/auth TestServicesOnlyFailsClosedByDefault: no certificate is refused with 401 unless AllowWithoutCertificate (dev)",
	"POST /internal/notifications 403": "kit/auth TestServicesOnlyFailsClosedByDefault: a certificate name outside the allow list (or the gateway) gets 403",
}

func keysOf(m map[string]any) []string {
	k := make([]string, 0, len(m))
	for name := range m {
		k = append(k, name)
	}
	sort.Strings(k)
	return k
}

func wantKeys(t *testing.T, what string, m map[string]any, required, optional []string) {
	t.Helper()
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
		if _, ok := m[k]; !ok {
			t.Errorf("%s: missing field %q in %v", what, k, keysOf(m))
		}
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			t.Errorf("%s: undocumented field %q (the contract lists %v + optional %v)", what, k, required, optional)
		}
	}
}

// TestOpenAPIContract drives every operation and status code that
// openapi.yaml documents against the real handlers, checks the shape of each
// body, and fails when the spec lists something the code does not do or the
// code answers with something the spec does not list.
func TestOpenAPIContract(t *testing.T) {
	spec, err := openapi.Operations("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for _, op := range spec {
		for _, st := range op.Statuses {
			documented[op.Key()+" "+st] = true
		}
	}
	observed := map[string]bool{}

	_, srv, tk := notifyHarness(t)
	alice, bob := tk.Token(t, "alice"), tk.Token(t, "bob")

	// call records the operation by its template, so "/notifications/abc/read"
	// counts for "/notifications/{id}/read".
	call := func(method, template, path, token string, body any) (int, map[string]any) {
		t.Helper()
		var rdr io.Reader
		if s, ok := body.(string); ok {
			rdr = strings.NewReader(s)
		} else if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		observed[method+" "+template+" "+itoa(resp.StatusCode)] = true
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	safeError := func(what string, m map[string]any, code string) {
		t.Helper()
		wantKeys(t, what, m, []string{"error", "code", "request_id"}, nil)
		if m["code"] != code {
			t.Errorf("%s: code = %v, want %q", what, m["code"], code)
		}
	}

	// POST /internal/notifications: 201 with the stored notification.
	st, item := call("POST", "/internal/notifications", "/internal/notifications", "", map[string]any{"user_id": "alice", "title": "First", "body": "b", "data": map[string]string{"k": "v"}})
	if st != 201 {
		t.Fatalf("internal send: %d %v", st, item)
	}
	wantKeys(t, "201 Notification", item, []string{"id", "title", "read", "created_at"}, []string{"body", "data"})
	if item["read"] != false || item["title"] != "First" || item["body"] != "b" || item["data"].(map[string]any)["k"] != "v" {
		t.Errorf("stored notification = %v", item)
	}
	if _, err := time.Parse(time.RFC3339Nano, item["created_at"].(string)); err != nil {
		t.Errorf("created_at is not RFC 3339: %v", item["created_at"])
	}
	// A notification without body and data omits both fields.
	_, plain := call("POST", "/internal/notifications", "/internal/notifications", "", map[string]any{"user_id": "alice", "title": "Second"})
	wantKeys(t, "201 Notification without optional fields", plain, []string{"id", "title", "read", "created_at"}, nil)
	// 400: not JSON, and a failed field rule. The body is {"error": ...} only.
	for _, bad := range []any{"not json", map[string]any{"title": "no recipient"}, map[string]any{"user_id": "alice"}, map[string]any{"user_id": "alice", "title": strings.Repeat("x", 201)}} {
		st, e := call("POST", "/internal/notifications", "/internal/notifications", "", bad)
		if st != 400 {
			t.Fatalf("invalid send %v: %d", bad, st)
		}
		wantKeys(t, "400 body", e, []string{"error"}, nil)
	}

	// GET /notifications: 200 with items newest first and the unread count.
	st, list := call("GET", "/notifications", "/notifications", alice, nil)
	if st != 200 {
		t.Fatalf("list: %d", st)
	}
	wantKeys(t, "200 list", list, []string{"items", "unread"}, nil)
	items := list["items"].([]any)
	if len(items) != 2 || list["unread"].(float64) != 2 {
		t.Fatalf("list = %v, want 2 items and unread 2", list)
	}
	if items[0].(map[string]any)["title"] != "Second" {
		t.Errorf("items are not newest first: %v", items)
	}
	for _, it := range items {
		wantKeys(t, "list item", it.(map[string]any), []string{"id", "title", "read", "created_at"}, []string{"body", "data"})
	}
	// limit and before.
	_, page := call("GET", "/notifications", "/notifications?limit=1", alice, nil)
	if len(page["items"].([]any)) != 1 {
		t.Errorf("limit=1 returned %v", page["items"])
	}
	for _, q := range []string{"limit=0", "limit=-3", "limit=abc", "limit=101"} {
		_, p := call("GET", "/notifications", "/notifications?"+q, alice, nil)
		if len(p["items"].([]any)) != 2 {
			t.Errorf("%s should fall back to the default of 20 and return both items, got %v", q, p["items"])
		}
	}
	firstID := items[0].(map[string]any)["id"].(string)
	secondID := items[1].(map[string]any)["id"].(string)
	_, older := call("GET", "/notifications", "/notifications?before="+firstID, alice, nil)
	if got := older["items"].([]any); len(got) != 1 || got[0].(map[string]any)["id"] != secondID {
		t.Errorf("before=<newest> = %v, want only the older item", got)
	}
	_, unknownBefore := call("GET", "/notifications", "/notifications?before=does-not-exist", alice, nil)
	if got := unknownBefore["items"]; got == nil || len(got.([]any)) != 0 {
		t.Errorf("an unknown before must give an empty page, got %v", got)
	}
	// Another user sees none of it, and the empty list is [] not null.
	_, bobList := call("GET", "/notifications", "/notifications", bob, nil)
	if got, ok := bobList["items"].([]any); !ok || len(got) != 0 || bobList["unread"].(float64) != 0 {
		t.Errorf("bob's list = %v, want items [] and unread 0", bobList)
	}
	// 401 without a token and with a bad one.
	st, e := call("GET", "/notifications", "/notifications", "", nil)
	if st != 401 {
		t.Fatalf("no token: %d", st)
	}
	safeError("401 without a token", e, "unauthorized")
	st, e = call("GET", "/notifications", "/notifications", "not.a.token", nil)
	if st != 401 {
		t.Fatalf("bad token: %d", st)
	}
	safeError("401 with a bad token", e, "invalid_token")

	// POST /notifications/{id}/read: 204, then still 204; 404 for another user's id and an unknown id.
	if st, _ := call("POST", "/notifications/{id}/read", "/notifications/"+firstID+"/read", alice, nil); st != 204 {
		t.Fatalf("mark read: %d", st)
	}
	if st, _ := call("POST", "/notifications/{id}/read", "/notifications/"+firstID+"/read", alice, nil); st != 204 {
		t.Fatalf("mark read twice: %d", st)
	}
	st, e = call("POST", "/notifications/{id}/read", "/notifications/"+secondID+"/read", bob, nil)
	if st != 404 {
		t.Fatalf("bob marking alice's notification: %d, want 404", st)
	}
	wantKeys(t, "404 body", e, []string{"error"}, nil)
	if st, _ := call("POST", "/notifications/{id}/read", "/notifications/nope/read", alice, nil); st != 404 {
		t.Fatalf("unknown id: %d, want 404", st)
	}
	if st, _ := call("POST", "/notifications/{id}/read", "/notifications/"+firstID+"/read", "", nil); st != 401 {
		t.Fatalf("mark read without a token: %d", st)
	}
	_, after := call("GET", "/notifications", "/notifications", alice, nil)
	if after["unread"].(float64) != 1 {
		t.Errorf("unread after marking one = %v, want 1", after["unread"])
	}
	// POST /notifications/read-all.
	if st, _ := call("POST", "/notifications/read-all", "/notifications/read-all", alice, nil); st != 204 {
		t.Fatalf("read-all: %d", st)
	}
	if st, _ := call("POST", "/notifications/read-all", "/notifications/read-all", "", nil); st != 401 {
		t.Fatalf("read-all without a token: %d", st)
	}
	_, after = call("GET", "/notifications", "/notifications", alice, nil)
	if after["unread"].(float64) != 0 {
		t.Errorf("unread after read-all = %v, want 0", after["unread"])
	}

	// GET /notifications/ws: 401 before the upgrade, 403 for a foreign origin, 101 otherwise.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/notifications/ws"
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil || resp == nil {
		t.Fatal("a socket without a token must be refused")
	}
	observed["GET /notifications/ws "+itoa(resp.StatusCode)] = true
	if resp.StatusCode != 401 {
		t.Errorf("socket without a token: %d, want 401", resp.StatusCode)
	}
	_, resp, err = websocket.DefaultDialer.Dial(wsURL+"?token="+alice, http.Header{"Origin": {"https://evil.example"}})
	if err == nil || resp == nil {
		t.Fatal("a foreign origin must be refused when WS_ORIGINS is empty")
	}
	observed["GET /notifications/ws "+itoa(resp.StatusCode)] = true
	if resp.StatusCode != 403 {
		t.Errorf("socket from a foreign origin: %d, want 403", resp.StatusCode)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL+"?token="+alice, nil)
	if err != nil {
		t.Fatalf("socket with a query token: %v", err)
	}
	defer conn.Close()
	observed["GET /notifications/ws "+itoa(resp.StatusCode)] = true
	if resp.StatusCode != 101 {
		t.Errorf("socket upgrade: %d, want 101", resp.StatusCode)
	}
	// The Authorization header works too (non-browser clients).
	conn2, resp2, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + alice}})
	if err != nil {
		t.Fatalf("socket with a bearer header: %v", err)
	}
	conn2.Close()
	_ = resp2

	// Every documented response was exercised, and nothing undocumented was seen.
	for key := range documented {
		if !observed[key] {
			if why, ok := coveredElsewhere[key]; ok {
				t.Logf("%s: covered by %s", key, why)
				continue
			}
			t.Errorf("openapi.yaml documents %q but no step of this test produced it", key)
		}
	}
	for key := range observed {
		if !documented[key] {
			t.Errorf("the service answered %q, which openapi.yaml does not document", key)
		}
	}
	for key := range coveredElsewhere {
		if !documented[key] {
			t.Errorf("coveredElsewhere names %q, which openapi.yaml does not document", key)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

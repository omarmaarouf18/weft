package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

const internalTok = "internal-token-internal-token-001"

func TestInboxLivePushAndBus(t *testing.T) {
	tk := testutil.NewTokens(t)
	env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
	s, err := service.New("notification", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	alice, bob := tk.Token(t, "alice"), tk.Token(t, "bob")

	do := func(method, path, token string, body any, hdr ...string) (int, map[string]any) {
		var b bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&b).Encode(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, &b)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Alice opens the live socket.
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/notifications/ws?token="+alice, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(100 * time.Millisecond)

	st, item := do("POST", "/internal/notifications", "", Request{UserID: "alice", Title: "Welcome", Body: "hello"})
	if st != 201 {
		t.Fatalf("internal send: %d %v", st, item)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, live, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(live), `"title":"Welcome"`) {
		t.Fatalf("live push: %s %v", live, err)
	}

	// Through the bus as well.
	if _, err := s.Publish(context.Background(), "notifications.send", Request{UserID: "alice", Title: "From the bus"}); err != nil {
		t.Fatal(err)
	}
	_, live, err = conn.ReadMessage()
	if err != nil || !strings.Contains(string(live), "From the bus") {
		t.Fatalf("bus push: %s %v", live, err)
	}

	st, list := do("GET", "/notifications", alice, nil)
	if st != 200 || list["unread"].(float64) != 2 || len(list["items"].([]any)) != 2 {
		t.Fatalf("list: %d %v", st, list)
	}
	first := list["items"].([]any)[0].(map[string]any)
	if first["title"] != "From the bus" {
		t.Fatalf("newest first: %v", first)
	}
	id := item["id"].(string)
	if st, _ := do("POST", "/notifications/"+id+"/read", bob, nil); st != 404 {
		t.Fatalf("bob marking alice's notification: %d, want 404", st)
	}
	if st, _ := do("POST", "/notifications/"+id+"/read", alice, nil); st != 204 {
		t.Fatalf("mark read: %d", st)
	}
	_, list = do("GET", "/notifications", alice, nil)
	if list["unread"].(float64) != 1 {
		t.Fatalf("unread after mark: %v", list["unread"])
	}
	_, page := do("GET", "/notifications?limit=1&before="+first["id"].(string), alice, nil)
	if items := page["items"].([]any); len(items) != 1 || items[0].(map[string]any)["title"] != "Welcome" {
		t.Fatalf("pagination: %v", page)
	}
	if _, bobList := do("GET", "/notifications", bob, nil); len(bobList["items"].([]any)) != 0 {
		t.Fatal("bob sees alice's notifications")
	}
}

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

func notifyHarness(t *testing.T) (*service.Service, *httptest.Server, *testutil.Tokens) {
	t.Helper()
	tk := testutil.NewTokens(t)
	env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
	s, err := service.New("notification", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv, tk
}

func inbox(t *testing.T, srv *httptest.Server, token string) []map[string]any {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+"/notifications", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Items []map[string]any `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.Items
}

func waitInbox(t *testing.T, srv *httptest.Server, token string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		items := inbox(t, srv, token)
		if len(items) >= n || time.Now().After(deadline) {
			return items
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNotificationsSendContract decodes the committed "notifications.send"
// payload, and the same payload with an unknown field added by a later v1.x
// producer, and checks both are delivered (docs/events.md).
func TestNotificationsSendContract(t *testing.T) {
	fixture, err := os.ReadFile("testdata/notifications.send.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(fixture, &m); err != nil {
		t.Fatal(err)
	}
	m["added_in_a_later_minor"] = []string{"anything"}
	withExtra, _ := json.Marshal(m)

	s, srv, tk := notifyHarness(t)
	for i, payload := range [][]byte{fixture, withExtra} {
		if _, err := s.Bus.Publish(context.Background(), "notifications.send", payload); err != nil {
			t.Fatal(err)
		}
		items := waitInbox(t, srv, tk.Token(t, "alice"), i+1)
		if len(items) != i+1 {
			t.Fatalf("after payload %d the inbox has %d items, want %d", i+1, len(items), i+1)
		}
		got := items[0]
		if got["title"] != "Welcome" || got["body"] != "hello" || got["data"].(map[string]any)["order"] != "42" {
			t.Fatalf("delivered notification = %v, want the fixture's title, body and data", got)
		}
	}
}

// TestNotificationsSendInvalidIsDeadLettered: a payload that fails validation
// (here: no user_id) is a permanent failure, so it goes to the dead letters at
// once instead of being retried (docs/events.md, "Dead letters").
func TestNotificationsSendInvalidIsDeadLettered(t *testing.T) {
	s, srv, tk := notifyHarness(t)
	if _, err := s.Bus.Publish(context.Background(), "notifications.send", []byte(`{"title":"No recipient"}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		dl, err := s.Bus.DeadLetters(context.Background(), "notifications.send", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(dl) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dead letters = %d, want 1", len(dl))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if items := inbox(t, srv, tk.Token(t, "alice")); len(items) != 0 {
		t.Fatalf("an invalid payload was delivered: %v", items)
	}
}

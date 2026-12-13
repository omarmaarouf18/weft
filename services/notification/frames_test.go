package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialInbox(t *testing.T, base, token string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(base, "http")+"/notifications/ws?token="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func readFrame(t *testing.T, c *websocket.Conn) (int, map[string]any) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, b, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("frame is not JSON: %s", b)
	}
	return mt, m
}

// TestSocketFrames pins docs/notification-api.md: the only frame the server
// sends is a text frame {"type":"notification","item":Notification}, it goes
// only to the recipient's sockets, and nothing the client sends changes that.
func TestSocketFrames(t *testing.T) {
	s, srv, tk := notifyHarness(t)
	_ = s
	alice, bob := tk.Token(t, "alice"), tk.Token(t, "bob")
	a1, a2, b1 := dialInbox(t, srv.URL, alice), dialInbox(t, srv.URL, alice), dialInbox(t, srv.URL, bob)
	time.Sleep(150 * time.Millisecond) // let the hub register the sockets

	do := func(body string) {
		t.Helper()
		resp, err := http.Post(srv.URL+"/internal/notifications", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatalf("send: %d", resp.StatusCode)
		}
	}
	do(`{"user_id":"alice","title":"Hello","body":"b","data":{"k":"v"}}`)

	for i, c := range []*websocket.Conn{a1, a2} {
		mt, f := readFrame(t, c)
		if mt != websocket.TextMessage {
			t.Errorf("socket %d: frame type %d, want a text frame", i, mt)
		}
		wantKeys(t, "frame", f, []string{"type", "item"}, nil)
		if f["type"] != "notification" {
			t.Errorf("socket %d: type = %v", i, f["type"])
		}
		it := f["item"].(map[string]any)
		wantKeys(t, "frame item", it, []string{"id", "title", "read", "created_at"}, []string{"body", "data"})
		if it["title"] != "Hello" || it["read"] != false {
			t.Errorf("socket %d: item = %v", i, it)
		}
	}
	// Bob's socket got nothing.
	_ = b1.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, b, err := b1.ReadMessage(); err == nil {
		t.Fatalf("bob received alice's notification: %s", b)
	}

	// The socket is push-only: whatever the client sends is ignored and the
	// connection stays open.
	for _, msg := range []string{`{"type":"ping"}`, `read-all`, ``} {
		if err := a1.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	do(`{"user_id":"alice","title":"After client frames"}`)
	if _, f := readFrame(t, a1); f["item"].(map[string]any)["title"] != "After client frames" {
		t.Errorf("frame after client messages = %v", f)
	}
	_, _ = readFrame(t, a2) // keep a2 drained
}

// TestSocketClosesOnOversizedFrame: a client frame over 64 KiB ends the
// connection (docs/notification-api.md, "Limits").
func TestSocketClosesOnOversizedFrame(t *testing.T) {
	_, srv, tk := notifyHarness(t)
	c := dialInbox(t, srv.URL, tk.Token(t, "alice"))
	// The server may close while the frame is still being written: the write
	// then fails (connection reset), which is the same outcome.
	if err := c.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 70<<10))); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("an oversized frame must close the connection")
	}
}

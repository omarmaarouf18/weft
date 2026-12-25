package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"go.uber.org/goleak"
)

// TestMain fails the package when any of its tests leaves a goroutine behind.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// Hub.Close ends the fan-out subscription and both pumps of every connection,
// although no client hangs up.
func TestHubCloseStopsEveryGoroutine(t *testing.T) {
	var h *Hub
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = h.Serve(w, r, Identity{UserID: r.URL.Query().Get("u")}, nil)
	}))
	defer srv.Close()
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	h = NewHub(Options{PubSub: pubsub.NewMemory(pubsub.MemoryOptions{})})
	for _, user := range []string{"alice", "bob", "carol"} {
		dial(t, srv, user, nil)
	}
	waitConns(t, h, 3)
	h.Close()
	waitEmpty(t, h)
}

// A connection that arrives once the hub is closed (http.Server.Shutdown does
// not wait for upgraded connections) is not served: nothing would ever
// disconnect it.
func TestClosedHubServesNobody(t *testing.T) {
	h := NewHub(Options{})
	srv := serve(t, h)
	h.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/?u=late", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := c.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Errorf("a connection to a closed hub stays open: %v", err)
	}
	waitEmpty(t, h)
}

// Joining a room while the connection is being closed (a revoked session, a
// slow client) must not leave the dead connection in the room for good.
func TestJoinDuringCloseLeavesNoRoom(t *testing.T) {
	h := NewHub(Options{})
	defer h.Close()
	for range 5000 {
		c := &Conn{hub: h, send: make(chan []byte, 1), rooms: map[string]struct{}{}}
		var wg sync.WaitGroup
		wg.Go(func() { c.Join("room") })
		wg.Go(c.Close)
		wg.Wait()
	}
	waitEmpty(t, h)
}

// Shutdown waits for a Handler that is still running and for what is queued to
// be sent, and gives up when its context ends.
func TestShutdownWaitsForHandlers(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	h := NewHub(Options{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = h.Serve(w, r, Identity{UserID: r.URL.Query().Get("u")}, func(c *Conn, _ []byte) {
			c.Send([]byte("queued"))
			close(started)
			<-release
			finished.Store(true)
		})
	}))
	defer srv.Close()
	c := dial(t, srv, "alice", nil)
	if err := c.WriteMessage(websocket.TextMessage, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with a running handler = %v, want the deadline", err)
	}
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Error("Shutdown returned before the handler")
	}
	if _, msg, err := c.ReadMessage(); err != nil || string(msg) != "queued" {
		t.Errorf("queued message: %q, %v", msg, err)
	}
	waitEmpty(t, h)
}

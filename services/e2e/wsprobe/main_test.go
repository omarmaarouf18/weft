package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeStack stands in for the gateway and the notification service: a socket
// per token, a logout that revokes the token and (when closeOnLogout) closes
// its socket, and an internal route that pushes to it.
type fakeStack struct {
	mu            sync.Mutex
	revoked       map[string]bool
	conns         map[string]*websocket.Conn
	closeOnLogout bool
}

func newFakeStack(closeOnLogout bool) *httptest.Server {
	f := &fakeStack{revoked: map[string]bool{}, conns: map[string]*websocket.Conn{}, closeOnLogout: closeOnLogout}
	mux := http.NewServeMux()
	up := websocket.Upgrader{}
	mux.HandleFunc("GET /api/v1/notifications/ws", func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		f.mu.Lock()
		revoked := f.revoked[tok]
		f.mu.Unlock()
		if revoked {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		// The client may push as soon as the upgrade answers, so the push
		// route waits on the lock until the socket is registered.
		f.mu.Lock()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			f.mu.Unlock()
			return
		}
		f.conns[tok] = c
		f.mu.Unlock()
		go func() { // read until the peer or the server closes
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}()
	})
	mux.HandleFunc("POST /api/v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.revoked[tok] = true
		c := f.conns[tok]
		f.mu.Unlock()
		if c != nil && f.closeOnLogout {
			_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "revoked"), time.Now().Add(time.Second))
			_ = c.Close()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /internal/notifications", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.conns {
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"notification","item":{"title":"`+titleOf(r)+`"}}`))
		}
		w.WriteHeader(http.StatusCreated)
	})
	return httptest.NewServer(mux)
}

func titleOf(r *http.Request) string {
	var b bytes.Buffer
	_, _ = b.ReadFrom(r.Body)
	s := b.String()
	i := strings.Index(s, `"title":"`)
	if i < 0 {
		return ""
	}
	s = s[i+len(`"title":"`):]
	return s[:strings.Index(s, `"`)]
}

func TestProbePasses(t *testing.T) {
	srv := newFakeStack(true)
	defer srv.Close()
	var out bytes.Buffer
	err := run([]string{"-api", srv.URL + "/api/v1", "-token", "t1", "-close-within", "3s"}, &out)
	if err != nil {
		t.Fatalf("probe failed: %v\n%s", err, out.String())
	}
	for _, want := range []string{"socket opened", "stayed open", "logged out", "server closed the socket", "refused on a new socket"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "t1") && strings.Contains(out.String(), "token=") {
		t.Errorf("output leaks the token:\n%s", out.String())
	}
}

func TestProbePushArrives(t *testing.T) {
	srv := newFakeStack(true)
	defer srv.Close()
	var out bytes.Buffer
	err := run([]string{"-api", srv.URL + "/api/v1", "-token", "t2", "-close-within", "3s",
		"-notify-url", srv.URL + "/internal/notifications", "-user", "u1"}, &out)
	if err != nil {
		t.Fatalf("probe failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "pushed notification arrived") {
		t.Errorf("no push step in the output:\n%s", out.String())
	}
}

func TestProbeUsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"missing token":    {"-api", "http://x"},
		"notify w/o user":  {"-api", "http://x", "-token", "t", "-notify-url", "http://x/n"},
		"cert without key": {"-api", "http://x", "-token", "t", "-cert", "c.pem"},
	} {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%s: want a usage error", name)
		}
	}
}

func TestProbeFailsWhenTheServerKeepsTheSocketOpen(t *testing.T) {
	srv := newFakeStack(false)
	defer srv.Close()
	var out bytes.Buffer
	err := run([]string{"-api", srv.URL + "/api/v1", "-token", "t3", "-close-within", "300ms"}, &out)
	if err == nil || !strings.Contains(err.Error(), "still open") {
		t.Fatalf("want a still-open failure, got %v\n%s", err, out.String())
	}
}

func TestSocketURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:8080/api/v1":   "ws://localhost:8080/api/v1/notifications/ws",
		"https://gw.example.com/api/v1/": "wss://gw.example.com/api/v1/notifications/ws",
	} {
		if got, err := socketURL(in); err != nil || got != want {
			t.Errorf("socketURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := socketURL("ftp://x"); err == nil {
		t.Error("socketURL accepted ftp")
	}
}

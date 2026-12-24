package service

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
)

func startWith(t *testing.T, env map[string]string, routes func(*Service)) string {
	t.Helper()
	m := map[string]string{"APP_ENV": "test", "PORT": "0"}
	for k, v := range env {
		m[k] = v
	}
	s, err := New("orders", WithGetenv(func(k string) string { return m[k] }), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	routes(s)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	_, port, _ := net.SplitHostPort(s.Addr())
	return "127.0.0.1:" + port
}

// A client that asks for a large response and never reads it must not hold
// the handler and its memory for as long as it likes.
func TestClientThatStopsReadingIsDisconnected(t *testing.T) {
	result := make(chan error, 1)
	addr := startWith(t, map[string]string{"HTTP_WRITE_TIMEOUT": "300ms"}, func(s *Service) {
		s.HandleFunc("GET /big", func(w http.ResponseWriter, r *http.Request) {
			buf := make([]byte, 1<<20)
			for i := 0; i < 256; i++ {
				if _, err := w.Write(buf); err != nil {
					result <- err
					return
				}
			}
			result <- nil
		})
	})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("256 MiB were written to a client that reads nothing")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler is still blocked on a client that reads nothing")
	}
}

// The bound is on a stalled client, not on the response: one that lasts
// longer than HTTP_WRITE_TIMEOUT arrives whole, also with pauses between
// writes.
func TestLongResponseOutlivesTheWriteTimeout(t *testing.T) {
	addr := startWith(t, map[string]string{"HTTP_WRITE_TIMEOUT": "200ms"}, func(s *Service) {
		s.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
			for i := 0; i < 3; i++ {
				_, _ = io.WriteString(w, "tick\n")
				_ = http.NewResponseController(w).Flush()
				time.Sleep(300 * time.Millisecond)
			}
			_, _ = io.WriteString(w, "end\n")
		})
	})
	res, err := http.Get("http://" + addr + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || string(b) != "tick\ntick\ntick\nend\n" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestMaxConnections(t *testing.T) {
	addr := startWith(t, map[string]string{"HTTP_MAX_CONNECTIONS": "1"}, func(s *Service) {
		s.HandleFunc("GET /x", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	})
	ask := func(wait time.Duration) (net.Conn, error) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_, _ = io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(wait))
		_, err = http.ReadResponse(bufio.NewReader(c), nil)
		return c, err
	}
	first, err := ask(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ask(300 * time.Millisecond)
	if err == nil {
		t.Fatal("a second connection was served while the first is open")
	}
	first.Close()
	_ = second.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := http.ReadResponse(bufio.NewReader(second), nil); err != nil {
		t.Fatalf("the waiting connection was not served after the first closed: %v", err)
	}
}

func TestGuardedConnKeepsAnExplicitDeadline(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &guardedConn{Conn: a, timeout: time.Hour, release: func() {}}
	defer c.Close()
	if err := c.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var ne net.Error
	if _, err := c.Write([]byte("x")); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("err = %v, want the caller's deadline to apply", err)
	}
	// Clearing it brings the listener's own bound back.
	c.timeout = 50 * time.Millisecond
	if err := c.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("x")); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("err = %v, want the write timeout", err)
	}
}

func TestConnectionSettingsAreChecked(t *testing.T) {
	for _, name := range []string{"HTTP_WRITE_TIMEOUT", "HTTP_MAX_CONNECTIONS"} {
		v := map[string]string{"HTTP_WRITE_TIMEOUT": "-1s", "HTTP_MAX_CONNECTIONS": "-1"}[name]
		_, err := New("orders", WithRegistry(obs.NewRegistry()), WithGetenv(func(k string) string {
			return map[string]string{"APP_ENV": "test", name: v}[k]
		}))
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%s: err = %v", name, v, err)
		}
	}
}

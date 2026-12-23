package ws

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// scriptedConn is a client that has already sent everything it ever will: the
// server reads those bytes, then EOF. What the server writes is dropped.
type scriptedConn struct{ in *bytes.Reader }

func (c scriptedConn) Read(p []byte) (int, error)       { return c.in.Read(p) }
func (c scriptedConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c scriptedConn) Close() error                     { return nil }
func (c scriptedConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c scriptedConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c scriptedConn) SetDeadline(time.Time) error      { return nil }
func (c scriptedConn) SetReadDeadline(time.Time) error  { return nil }
func (c scriptedConn) SetWriteDeadline(time.Time) error { return nil }

type hijackable struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h hijackable) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

// frame is one client frame with an all-zero mask, so the payload is readable
// in the corpus.
func frame(first byte, payload string) []byte {
	n := len(payload)
	if n > 125 {
		return append([]byte{first, 0x80 | 126, byte(n >> 8), byte(n), 0, 0, 0, 0}, payload...)
	}
	return append([]byte{first, 0x80 | byte(n), 0, 0, 0, 0}, payload...)
}

// FuzzFrames sends arbitrary bytes over an upgraded connection. The hub must
// not panic, must never hand the application a message over the limit, and
// must forget the connection when it ends, however it ended.
func FuzzFrames(f *testing.F) {
	const limit = 256
	join := func(b ...[]byte) []byte { return bytes.Join(b, nil) }
	for _, b := range [][]byte{
		nil,
		frame(0x81, "hello"),
		frame(0x82, "\x00\xff"),
		join(frame(0x81, "one"), frame(0x81, "two"), frame(0x88, "\x03\xe8")),
		join(frame(0x01, "frag"), frame(0x89, "ping"), frame(0x80, "ment")),
		join(frame(0x01, string(make([]byte, 200))), frame(0x80, string(make([]byte, 200)))), // over the limit in two frames
		frame(0x81, string(make([]byte, limit))),
		frame(0x81, string(make([]byte, limit+1))),
		frame(0x81, "\xff\xfe"),                                                  // text that is not UTF-8
		frame(0x88, "\x00"),                                                      // a close frame with half a code
		frame(0x80, "continuation of nothing"),                                   //
		frame(0x89, string(make([]byte, 126))),                                   // a control frame that is too long
		frame(0xf1, "reserved bits"),                                             //
		{0x81, 0x05, 'h', 'e', 'l', 'l', 'o'},                                    // not masked
		{0x81, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, // a negative 64-bit length
		{0x81, 0xff, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, // the largest one
		{0x81, 0xfe, 0x01},
	} {
		f.Add(b)
	}
	h := NewHub(Options{MaxMessageBytes: limit, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	f.Cleanup(h.Close)
	f.Fuzz(func(t *testing.T, sent []byte) {
		r := httptest.NewRequest(http.MethodGet, "/ws", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		w := hijackable{httptest.NewRecorder(), scriptedConn{bytes.NewReader(sent)}}
		err := h.Serve(w, r, Identity{UserID: "u"}, func(c *Conn, msg []byte) {
			if len(msg) > limit {
				t.Errorf("a %d-byte message got past the %d-byte limit", len(msg), limit)
			}
			c.Join(string(msg))
			c.Send(msg)
		})
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
		waitEmpty(t, h)
	})
}

// waitEmpty waits until the hub holds no connection and no room: both are
// cleaned up shortly after a connection closes.
func waitEmpty(t *testing.T, h *Hub) {
	t.Helper()
	var conns, rooms int
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Microsecond) {
		h.mu.RLock()
		conns, rooms = len(h.conns), len(h.rooms)
		h.mu.RUnlock()
		if conns == 0 && rooms == 0 {
			return
		}
	}
	t.Fatalf("the hub still holds %d connections and %d rooms", conns, rooms)
}

package service

import (
	"net"
	"sync"
	"time"
)

// writeChunk is how much one write deadline covers. A client that is only
// slow keeps moving the deadline; one that stopped reading does not.
const writeChunk = 64 << 10

// guard bounds what clients can hold open on ln: a connection that takes
// nothing for writeTimeout is closed, and at most maxConns are open at once
// (more wait in the kernel's backlog). Zero turns either off.
//
// http.Server.WriteTimeout is not used for this: it bounds the whole
// response, so it would also cut long downloads and event streams.
func guard(ln net.Listener, writeTimeout time.Duration, maxConns int) net.Listener {
	if writeTimeout <= 0 && maxConns <= 0 {
		return ln
	}
	g := &guardedListener{Listener: ln, timeout: writeTimeout, done: make(chan struct{})}
	if maxConns > 0 {
		g.slots = make(chan struct{}, maxConns)
	}
	return g
}

type guardedListener struct {
	net.Listener
	timeout time.Duration
	slots   chan struct{} // nil: no limit
	done    chan struct{}
	once    sync.Once
}

func (g *guardedListener) Accept() (net.Conn, error) {
	if g.slots != nil {
		select {
		case g.slots <- struct{}{}:
		case <-g.done:
			return nil, net.ErrClosed
		}
	}
	c, err := g.Listener.Accept()
	if err != nil {
		g.release()
		return nil, err
	}
	return &guardedConn{Conn: c, timeout: g.timeout, release: sync.OnceFunc(g.release)}, nil
}

func (g *guardedListener) release() {
	if g.slots != nil {
		<-g.slots
	}
}

func (g *guardedListener) Close() error {
	g.once.Do(func() { close(g.done) })
	return g.Listener.Close()
}

// guardedConn gives every chunk it writes a deadline of its own, unless the
// code using the connection set one (WebSockets do).
type guardedConn struct {
	net.Conn
	timeout time.Duration
	release func()

	mu       sync.Mutex
	explicit bool // a write deadline set from outside is in force
}

func (c *guardedConn) Write(b []byte) (int, error) {
	if c.timeout <= 0 {
		return c.Conn.Write(b)
	}
	written := 0
	for {
		chunk := b[written:min(len(b), written+writeChunk)]
		if err := c.extend(); err != nil {
			return written, err
		}
		n, err := c.Conn.Write(chunk)
		written += n
		if err != nil || written >= len(b) {
			return written, err
		}
	}
}

func (c *guardedConn) extend() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.explicit {
		return nil
	}
	return c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
}

func (c *guardedConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.explicit = !t.IsZero()
	return c.Conn.SetWriteDeadline(t)
}

func (c *guardedConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.explicit = !t.IsZero()
	return c.Conn.SetDeadline(t)
}

// CloseWrite is what net/http uses, when the connection has it, to let the
// client read the last response before the connection goes away.
func (c *guardedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *guardedConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

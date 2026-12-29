package tlsx

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// reloadEvery is how often, at most, a handshake looks at the files again. A
// renewed certificate is therefore in use within this time, and a busy
// listener reads three small files every few seconds, not on each connection.
const reloadEvery = 5 * time.Second

// Current returns c with the certificate and the CA pool as they are in the
// files now, for a config built by ServerConfig, ClientConfig or
// TwoIdentities (or a Clone of one). Any other config, nil included, is
// returned as it is.
//
// The result is a snapshot for one handshake: ask again for the next one.
// Most code does not call it: a service's listeners, Service.Client,
// Service.HTTPClient and drivers/grpc already do. A config that is used
// directly keeps the files as they were when it was built.
//
// Files that cannot be used (missing, half written, a certificate that does
// not match its key, expired or not yet valid) change nothing: the previous
// certificate and CA stay in use, a warning is logged, and the files are read
// again on a later handshake.
func Current(c *tls.Config) *tls.Config {
	l := liveOf(c)
	if l == nil {
		return c
	}
	out := c.Clone()
	l.refresh(out)
	return out
}

// Listening returns the config to give to a listener so that every new
// connection is served with the current files (see Current). protos are the
// protocols the listener speaks, most preferred first ("h2", "http/1.1"); they
// must be named here because a server that adds its own to a copy of the
// config cannot reach the one used per connection. A config that Current
// would return as it is, nil included, is returned as it is.
func Listening(c *tls.Config, protos ...string) *tls.Config {
	if liveOf(c) == nil {
		return c
	}
	base := c.Clone()
	base.NextProtos = append([]string(nil), protos...)
	out := base.Clone()
	// Session tickets stay valid across a reload (their keys belong to out),
	// but crypto/tls checks a resumed client certificate against the
	// ClientCAs returned here, so a retired CA cannot come back that way.
	out.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return Current(base), nil }
	return out
}

// Transport returns a RoundTripper that sends requests through t with c as its
// TLS config, always with the current files (see Current): after a change new
// connections use the new files, idle connections made with the old ones are
// closed, and requests under way finish on theirs. t must not be used or
// changed afterwards. When Current would return c as it is, the result is t.
func Transport(t *http.Transport, c *tls.Config) http.RoundTripper {
	t.TLSClientConfig = c
	l := liveOf(c)
	if l == nil || l.source == nil {
		return t
	}
	rt := &reloadingTransport{config: c, source: l.source, made: l.source.current()}
	t.TLSClientConfig = Current(c)
	rt.t.Store(t)
	return rt
}

// reloadingTransport replaces its http.Transport when the files change. Doing
// it per connection (DialTLSContext) would lose what net/http decides at that
// point, such as speaking HTTP/1.1 for a WebSocket upgrade.
type reloadingTransport struct {
	config *tls.Config
	source *reloader
	t      atomic.Pointer[http.Transport]

	mu   sync.Mutex
	made *material // what t was built from
}

func (r *reloadingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return r.transport().RoundTrip(req)
}

// CloseIdleConnections lets http.Client.CloseIdleConnections work.
func (r *reloadingTransport) CloseIdleConnections() { r.t.Load().CloseIdleConnections() }

func (r *reloadingTransport) transport() *http.Transport {
	m := r.source.current()
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.t.Load()
	if m == r.made {
		return old
	}
	next := old.Clone()
	// net/http adds "h2" to the config it is given: start from ours again.
	next.TLSClientConfig = Current(r.config)
	r.made = m
	r.t.Store(next)
	old.CloseIdleConnections()
	return next
}

// live marks a config as reloadable and carries how. It travels in
// ClientSessionCache because that field survives Clone and can be recognised
// by type; it is never used as a cache: servers ignore the field, and client
// configs that carry it have SessionTicketsDisabled, which is also what no
// cache means to a client.
type live struct {
	// refresh sets the current certificate and CA pool on a private copy.
	refresh func(*tls.Config)
	// source is set on client configs, for Transport to notice a change.
	source *reloader
}

func (*live) Get(string) (*tls.ClientSessionState, bool) { return nil, false }
func (*live) Put(string, *tls.ClientSessionState)        {}

func liveOf(c *tls.Config) *live {
	if c == nil {
		return nil
	}
	l, _ := c.ClientSessionCache.(*live)
	return l
}

// material is what the files of one identity hold.
type material struct {
	certPEM, keyPEM, caPEM []byte
	cert                   tls.Certificate
	pool                   *x509.CertPool // nil without a CA file
}

func readMaterial(f Files) (*material, error) {
	m := &material{}
	for _, x := range []struct {
		path string
		into *[]byte
	}{{f.Cert, &m.certPEM}, {f.Key, &m.keyPEM}, {f.CA, &m.caPEM}} {
		if x.path == "" {
			continue
		}
		// #nosec G304 //nolint:gosec -- paths are loaded from bootstrap configuration, not user controlled
		b, err := os.ReadFile(x.path)
		if err != nil {
			return nil, err
		}
		*x.into = b
	}
	return m, nil
}

func (m *material) same(o *material) bool {
	return bytes.Equal(m.certPEM, o.certPEM) && bytes.Equal(m.keyPEM, o.keyPEM) && bytes.Equal(m.caPEM, o.caPEM)
}

func (m *material) parse(withCA bool) error {
	cert, err := tls.X509KeyPair(m.certPEM, m.keyPEM)
	if err != nil {
		return fmt.Errorf("certificate and key: %w", err)
	}
	m.cert = cert
	if withCA {
		m.pool = x509.NewCertPool()
		if !m.pool.AppendCertsFromPEM(m.caPEM) {
			return errors.New("the CA file holds no certificate")
		}
	}
	return nil
}

// reloader keeps the last good material of one set of files.
type reloader struct {
	files Files
	every time.Duration
	cur   atomic.Pointer[material]

	mu      sync.Mutex // held by the one handshake that reads the files
	checked time.Time
	failure string // last logged problem, so it is logged once
}

// newReloader starts from the files as they are now. The caller has just
// loaded them, so a problem here means they changed in between.
func newReloader(f Files) (*reloader, error) {
	m, err := readMaterial(f)
	if err == nil {
		err = m.parse(f.CA != "")
	}
	if err != nil {
		return nil, fmt.Errorf("tlsx: %w", err)
	}
	r := &reloader{files: f, every: reloadEvery, checked: time.Now()}
	r.cur.Store(m)
	return r, nil
}

// current returns the material to use for one handshake. At most one
// handshake reads the files; the others go on with what is known, so a slow
// disk does not hold up new connections.
func (r *reloader) current() *material {
	if r.mu.TryLock() {
		defer r.mu.Unlock()
		if now := time.Now(); now.Sub(r.checked) >= r.every {
			r.checked = now
			r.check(now)
		}
	}
	return r.cur.Load()
}

func (r *reloader) check(now time.Time) {
	old := r.cur.Load()
	next, err := readMaterial(r.files)
	if err == nil && next.same(old) {
		r.failure = ""
		return
	}
	if err == nil {
		err = next.parse(r.files.CA != "")
	}
	if err == nil && !bytes.Equal(next.certPEM, old.certPEM) {
		if leaf := next.cert.Leaf; now.After(leaf.NotAfter) || now.Before(leaf.NotBefore) {
			err = fmt.Errorf("the certificate is valid from %s to %s, not now",
				leaf.NotBefore.UTC().Format(time.RFC3339), leaf.NotAfter.UTC().Format(time.RFC3339))
		}
	}
	if err != nil {
		if msg := err.Error(); msg != r.failure {
			r.failure = msg
			slog.Warn("tls files changed but cannot be used; keeping the previous certificate and CA",
				slog.String("cert_path", r.files.Cert), slog.String("error", msg))
		}
		return
	}
	r.failure = ""
	r.cur.Store(next)
	slog.Info("tls files reloaded", slog.String("cert_path", r.files.Cert),
		slog.Time("not_after", next.cert.Leaf.NotAfter), slog.Bool("ca_changed", !bytes.Equal(next.caPEM, old.caPEM)))
}

// serverSide and clientSide make a config that was built from f reloadable.
func serverSide(c *tls.Config, f Files) (*tls.Config, error) {
	r, err := newReloader(f)
	if err != nil {
		return nil, err
	}
	return serverSideOf(c, r), nil
}

func clientSide(c *tls.Config, f Files) (*tls.Config, error) {
	r, err := newReloader(f)
	if err != nil {
		return nil, err
	}
	return clientSideOf(c, r), nil
}

func serverSideOf(c *tls.Config, r *reloader) *tls.Config {
	c.ClientSessionCache = &live{refresh: func(c *tls.Config) {
		m := r.current()
		c.Certificates = []tls.Certificate{m.cert}
		if m.pool != nil {
			c.ClientCAs = m.pool
		}
	}}
	return c
}

func clientSideOf(c *tls.Config, r *reloader) *tls.Config {
	c.SessionTicketsDisabled = true // see live
	c.ClientSessionCache = &live{source: r, refresh: func(c *tls.Config) {
		m := r.current()
		c.Certificates = []tls.Certificate{m.cert}
		c.RootCAs = m.pool
	}}
	return c
}

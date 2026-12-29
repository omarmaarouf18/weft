package tlsx

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// reloadableServer and reloadableClient are ServerConfig and ClientConfig
// outside dev, looking at the files on every handshake.
func reloadableServer(t *testing.T, f Files) *tls.Config {
	t.Helper()
	c, err := LoadServerTLSConfig(f.Cert, f.Key, f.CA)
	if err != nil {
		t.Fatal(err)
	}
	return withoutWait(t, c, f, serverSideOf)
}

func reloadableClient(t *testing.T, f Files) *tls.Config {
	t.Helper()
	c, err := LoadClientTLSConfig(f.Cert, f.Key, f.CA)
	if err != nil {
		t.Fatal(err)
	}
	return withoutWait(t, c, f, clientSideOf)
}

func withoutWait(t *testing.T, c *tls.Config, f Files, side func(*tls.Config, *reloader) *tls.Config) *tls.Config {
	t.Helper()
	r, err := newReloader(f)
	if err != nil {
		t.Fatal(err)
	}
	r.every = 0
	return side(c, r)
}

// install copies the files of src over those of dst, as a renewal does.
func install(t *testing.T, dst, src Files) {
	t.Helper()
	for _, p := range [][2]string{{dst.Cert, src.Cert}, {dst.Key, src.Key}, {dst.CA, src.CA}} {
		b, err := os.ReadFile(p[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p[0], b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	b, old := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// server answers every request with the caller's name, and its own serial in
// a header, over the listener config a service uses.
func server(t *testing.T, c *tls.Config) (url string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         Listening(c, "h2", "http/1.1"),
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelInfo),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Proto+" "+PeerName(r.TLS)+" "+r.TLS.PeerCertificates[0].SerialNumber.String())
		}),
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String()
}

// get returns the body and the serial of the server's certificate.
func get(c *http.Client, url string) (body, serial string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), resp.TLS.PeerCertificates[0].SerialNumber.String(), err
}

func httpClient(c *tls.Config) *http.Client {
	c = c.Clone()
	c.ServerName = "billing"
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Transport: Transport(t, c)}
}

// TestReloadWithoutRestart renews certificates and replaces the CA in the
// files of a running server and a running client, following the runbook
// (docs/OPERATIONS.md, "Rotating keys"). Neither is restarted.
func TestReloadWithoutRestart(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
	billing, orders := serviceFiles(t, oldCA, "billing", oldCA), serviceFiles(t, oldCA, "orders", oldCA)
	url := server(t, reloadableServer(t, billing))
	client := httpClient(reloadableClient(t, orders))
	fresh := func() { client.CloseIdleConnections() } // a new handshake, to see the server's new certificate

	seen := map[string]bool{}
	step := func(name string) {
		t.Helper()
		fresh()
		body, serial, err := get(client, url)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.HasPrefix(body, "HTTP/2.0 orders ") {
			t.Fatalf("%s: got %q, want an HTTP/2 call by orders", name, body)
		}
		if seen[serial] || seen[body] {
			t.Fatalf("%s: a certificate from before the change is still in use", name)
		}
		seen[serial], seen[body] = true, true
	}
	step("before")
	install(t, billing, serviceFiles(t, oldCA, "billing", oldCA))
	install(t, orders, serviceFiles(t, oldCA, "orders", oldCA))
	step("renewed under the same CA")

	install(t, billing, serviceFiles(t, oldCA, "billing", oldCA, newCA))
	install(t, orders, serviceFiles(t, oldCA, "orders", oldCA, newCA))
	step("both CAs trusted")
	install(t, billing, serviceFiles(t, newCA, "billing", oldCA, newCA))
	install(t, orders, serviceFiles(t, newCA, "orders", oldCA, newCA))
	step("certificates of the new CA")
	install(t, billing, serviceFiles(t, newCA, "billing", newCA))
	install(t, orders, serviceFiles(t, newCA, "orders", newCA))
	step("old CA removed")

	// The retired CA is refused in both directions, still without a restart.
	stale := httpClient(reloadableClient(t, serviceFiles(t, oldCA, "orders", oldCA, newCA)))
	if _, _, err := get(stale, url); err == nil {
		t.Fatal("the server accepted a certificate of the removed CA")
	}
	staleURL := server(t, reloadableServer(t, serviceFiles(t, oldCA, "billing", oldCA, newCA)))
	if _, _, err := get(client, staleURL); err == nil {
		t.Fatal("the client accepted a server certificate of the removed CA")
	}
}

// TestReloadDropsIdleConnections: the pool must not go on using a connection
// made with the replaced certificate.
func TestReloadDropsIdleConnections(t *testing.T) {
	ca := newTestCA(t, "ca")
	orders := serviceFiles(t, ca, "orders", ca)
	url := server(t, reloadableServer(t, serviceFiles(t, ca, "billing", ca)))
	client := httpClient(reloadableClient(t, orders))
	before, _, err := get(client, url)
	if err != nil {
		t.Fatal(err)
	}
	if same, _, err := get(client, url); err != nil || same != before {
		t.Fatalf("nothing changed, got %q then %q, %v", before, same, err)
	}
	install(t, orders, serviceFiles(t, ca, "orders", ca))
	after, _, err := get(client, url)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatal("the request reused a connection of the old certificate")
	}
}

// TestReloadRefusesResumedSessionOfRemovedCA: a client that holds a session
// ticket cannot use it to outlive the removal of its CA.
func TestReloadRefusesResumedSessionOfRemovedCA(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
			billing := serviceFiles(t, newCA, "billing", oldCA, newCA)
			url := server(t, reloadableServer(t, billing))
			thief := serviceFiles(t, oldCA, "orders", newCA)
			cc, err := LoadClientTLSConfig(thief.Cert, thief.Key, thief.CA)
			if err != nil {
				t.Fatal(err)
			}
			cc.ServerName, cc.MaxVersion = "billing", version
			cc.ClientSessionCache = tls.NewLRUClientSessionCache(8)
			dial := func() (resumed bool, err error) {
				tr := &http.Transport{TLSClientConfig: cc.Clone()}
				defer tr.CloseIdleConnections()
				resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(url)
				if err != nil {
					return false, err
				}
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				return resp.TLS.DidResume, err
			}
			if _, err := dial(); err != nil {
				t.Fatal(err)
			}
			if resumed, err := dial(); err != nil || !resumed {
				t.Fatalf("resumed=%v err=%v, want a resumed session (else this test proves nothing)", resumed, err)
			}
			install(t, billing, serviceFiles(t, newCA, "billing", newCA))
			if resumed, err := dial(); err == nil {
				t.Fatalf("the removed CA was accepted (resumed=%v)", resumed)
			}
		})
	}
}

// TestReloadFailureKeepsTheOldFiles covers every way a rotation can be caught
// half done or be wrong.
func TestReloadFailureKeepsTheOldFiles(t *testing.T) {
	ca := newTestCA(t, "ca")
	expired := func(t *testing.T) Files {
		old := certValidity
		certValidity = [2]time.Duration{-2 * time.Hour, -time.Hour}
		defer func() { certValidity = old }()
		return serviceFiles(t, ca, "billing", ca)
	}
	for name, breakIt := range map[string]func(t *testing.T, f Files){
		"certificate without its key": func(t *testing.T, f Files) {
			next := serviceFiles(t, ca, "billing", ca)
			copyFile(t, f.Cert, next.Cert)
		},
		"empty certificate": func(t *testing.T, f Files) { write(t, f.Cert, "") },
		"garbage CA":        func(t *testing.T, f Files) { write(t, f.CA, "not a certificate") },
		"missing key": func(t *testing.T, f Files) {
			if err := os.Remove(f.Key); err != nil {
				t.Fatal(err)
			}
		},
		"expired certificate": func(t *testing.T, f Files) { install(t, f, expired(t)) },
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			billing := serviceFiles(t, ca, "billing", ca)
			url := server(t, reloadableServer(t, billing))
			client := httpClient(reloadableClient(t, serviceFiles(t, ca, "orders", ca)))
			_, before, err := get(client, url)
			if err != nil {
				t.Fatal(err)
			}
			breakIt(t, billing)
			for range 3 {
				client.CloseIdleConnections()
				_, serial, err := get(client, url)
				if err != nil {
					t.Fatalf("the server stopped working: %v", err)
				}
				if serial != before {
					t.Fatal("the server changed its certificate")
				}
			}
			if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
				t.Fatalf("%d warnings, want 1:\n%s", n, logs)
			}
			// Finishing the rotation is picked up.
			install(t, billing, serviceFiles(t, ca, "billing", ca))
			client.CloseIdleConnections()
			if _, serial, err := get(client, url); err != nil || serial == before {
				t.Fatalf("the finished rotation was not picked up (err=%v)", err)
			}
		})
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, dst, src string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dst, string(b))
}

// TestTwoIdentitiesReload renews both certificates of a public listener.
func TestTwoIdentitiesReload(t *testing.T) {
	ca, edge := newTestCA(t, "mesh"), newTestCA(t, "edge")
	mesh, public := serviceFiles(t, ca, "gateway", ca), serviceFiles(t, edge, "app.example", edge)
	public.CA = ""
	pc, err := tls.LoadX509KeyPair(public.Cert, public.Key)
	if err != nil {
		t.Fatal(err)
	}
	external := withoutWait(t, &tls.Config{Certificates: []tls.Certificate{pc}, MinVersion: tls.VersionTLS12}, public, serverSideOf)
	both, err := TwoIdentities(external, reloadableServer(t, mesh), "gateway")
	if err != nil {
		t.Fatal(err)
	}
	served := func(name string) string {
		t.Helper()
		lc := Listening(both)
		c, err := lc.GetConfigForClient(nil)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := c.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
		if err != nil {
			t.Fatal(err)
		}
		return cert.Leaf.SerialNumber.String()
	}
	mesh1, public1 := served("gateway"), served("app.example")
	if mesh1 == public1 {
		t.Fatal("one certificate for both names")
	}
	next := serviceFiles(t, edge, "app.example", edge)
	copyFile(t, public.Cert, next.Cert)
	copyFile(t, public.Key, next.Key)
	if served("app.example") == public1 || served("gateway") != mesh1 {
		t.Fatal("renewing the public certificate must change it and only it")
	}
	install(t, mesh, serviceFiles(t, ca, "gateway", ca))
	if served("gateway") == mesh1 {
		t.Fatal("the renewed mesh certificate is not served")
	}
}

// TestReloadIsThrottled: within reloadEvery the files are not read again.
func TestReloadIsThrottled(t *testing.T) {
	ca := newTestCA(t, "ca")
	f := serviceFiles(t, ca, "billing", ca)
	c, err := ServerConfig(f, false)
	if err != nil {
		t.Fatal(err)
	}
	first := Current(c).Certificates[0].Leaf.SerialNumber.String()
	install(t, f, serviceFiles(t, ca, "billing", ca))
	if got := Current(c).Certificates[0].Leaf.SerialNumber.String(); got != first {
		t.Fatal("the files were read again at once")
	}
}

// TestNotReloadable: configs from elsewhere pass through untouched.
func TestNotReloadable(t *testing.T) {
	c := &tls.Config{MinVersion: tls.VersionTLS13}
	if Current(nil) != nil || Current(c) != c || Listening(nil) != nil || Listening(c, "h2") != c {
		t.Fatal("a config that has no files was changed")
	}
	tr := &http.Transport{}
	if Transport(tr, c) != http.RoundTripper(tr) || tr.TLSClientConfig != c {
		t.Fatal("Transport must return t with c")
	}
}

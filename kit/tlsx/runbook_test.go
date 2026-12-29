package tlsx

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// certValidity is when the certificates of serviceFiles are valid, from now.
var certValidity = [2]time.Duration{-time.Hour, time.Hour}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serviceFiles issues a certificate for service from ca, writes it with its
// key and the trusted CA bundle into a new directory, and returns the
// paths, as TLS_CERT_PATH, TLS_KEY_PATH and TLS_CA_PATH would name them.
func serviceFiles(t *testing.T, ca testCA, service string, trust ...testCA) Files {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: service},
		DNSNames:  []string{service},
		NotBefore: time.Now().Add(certValidity[0]), NotAfter: time.Now().Add(certValidity[1]),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	var bundle []byte
	for _, c := range trust {
		bundle = append(bundle, c.pem...)
	}
	dir := t.TempDir()
	f := Files{Cert: filepath.Join(dir, "cert.pem"), Key: filepath.Join(dir, "key.pem"), CA: filepath.Join(dir, "ca.pem")}
	for path, data := range map[string][]byte{
		f.Cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		f.Key:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}),
		f.CA:   bundle,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// call makes one mutual-TLS connection from client to server with the
// production policy (ServerConfig and ClientConfig outside dev). It
// returns the service name the server saw, or the first handshake error
// of either side.
func call(t *testing.T, server, client Files, serverName string) (string, error) {
	t.Helper()
	sc, err := ServerConfig(server, false)
	if err != nil {
		t.Fatal(err)
	}
	cc, err := ClientConfig(client, false)
	if err != nil {
		t.Fatal(err)
	}
	cc.ServerName = serverName
	ln, err := tls.Listen("tcp", "127.0.0.1:0", sc)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type result struct {
		peer string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- result{err: err}
			return
		}
		defer c.Close()
		tc := c.(*tls.Conn)
		_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
		if err := tc.Handshake(); err != nil {
			done <- result{err: err}
			return
		}
		cs := tc.ConnectionState()
		_, err = tc.Write([]byte("ok"))
		done <- result{peer: PeerName(&cs), err: err}
	}()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), cc)
	var clientErr error
	if err != nil {
		clientErr = err
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2)
		_, clientErr = io.ReadFull(conn, buf)
		_ = conn.Close()
	}
	r := <-done
	if r.err != nil {
		return "", r.err
	}
	return r.peer, clientErr
}

// TestRunbookServiceCertificates follows docs/OPERATIONS.md "Rotating
// keys", service certificates: renewing certificates under the same CA,
// then changing the CA, rolled one service at a time. Two services,
// "orders" (the client) and "billing" (the server), keep talking at every
// step, and a certificate the runbook has retired is refused.
func TestRunbookServiceCertificates(t *testing.T) {
	oldCA, newCA := newTestCA(t, "weft internal CA 2026"), newTestCA(t, "weft internal CA 2027")
	works := func(step string, server, client Files) {
		t.Helper()
		peer, err := call(t, server, client, "billing")
		if err != nil {
			t.Fatalf("%s: orders cannot call billing: %v", step, err)
		}
		if peer != "orders" {
			t.Fatalf("%s: billing saw the caller as %q, want orders", step, peer)
		}
	}
	fails := func(step string, server, client Files) {
		t.Helper()
		if _, err := call(t, server, client, "billing"); err == nil {
			t.Fatalf("%s: the call succeeded, want a handshake failure", step)
		}
	}

	// Renewal under the same CA: old and new certificates mix freely
	// while they roll out.
	billing, orders := serviceFiles(t, oldCA, "billing", oldCA), serviceFiles(t, oldCA, "orders", oldCA)
	works("before", billing, orders)
	renewedBilling := serviceFiles(t, oldCA, "billing", oldCA)
	works("renewal, server rolled first", renewedBilling, orders)
	renewedOrders := serviceFiles(t, oldCA, "orders", oldCA)
	works("renewal, client rolled first", billing, renewedOrders)
	works("renewal done", renewedBilling, renewedOrders)
	billing, orders = renewedBilling, renewedOrders

	// Changing the CA. Step 1: every service trusts both CAs (its
	// certificate is still from the old one).
	trustBoth := func(service string) Files { return serviceFiles(t, oldCA, service, oldCA, newCA) }
	billing1 := trustBoth("billing")
	works("CA step 1, server rolled first", billing1, orders)
	orders1 := trustBoth("orders")
	works("CA step 1, client rolled first", billing, orders1)
	works("CA step 1 done", billing1, orders1)

	// Step 2, once step 1 is everywhere: certificates from the new CA,
	// still trusting both.
	billing2 := serviceFiles(t, newCA, "billing", oldCA, newCA)
	orders2 := serviceFiles(t, newCA, "orders", oldCA, newCA)
	works("CA step 2, server rolled first", billing2, orders1)
	works("CA step 2, client rolled first", billing1, orders2)
	works("CA step 2 done", billing2, orders2)
	// Step 2 before step 1 has reached a service breaks it: a service that
	// trusts only the old CA refuses certificates of the new one, both
	// ways.
	fails("new certificate before trust: server", billing, orders2)
	fails("new certificate before trust: client", billing2, orders)

	// Step 3, once every certificate is from the new CA: trust only it.
	billing3 := serviceFiles(t, newCA, "billing", newCA)
	orders3 := serviceFiles(t, newCA, "orders", newCA)
	works("CA step 3, server rolled first", billing3, orders2)
	works("CA step 3, client rolled first", billing2, orders3)
	works("CA step 3 done", billing3, orders3)
	// A certificate of the retired CA is refused, as server and as client.
	fails("retired CA: client certificate", billing3, orders1)
	fails("retired CA: server certificate", billing1, orders3)
}

package grpcx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

func writeFiles(t *testing.T, ca *testCA, f tlsx.Files, name string) {
	t.Helper()
	leaf := ca.leaf(t, name)
	key, err := x509.MarshalPKCS8PrivateKey(leaf.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	for path, b := range map[string]*pem.Block{
		f.Cert: {Type: "CERTIFICATE", Bytes: leaf.Certificate[0]},
		f.Key:  {Type: "PRIVATE KEY", Bytes: key},
		f.CA:   {Type: "CERTIFICATE", Bytes: ca.cert.Raw},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCertificatesReloadWithoutRestart changes the CA and both certificates of
// a running gRPC server and client: new connections of Dial and NewServer use
// them. The rules of the reload are tested in kit/tlsx.
func TestCertificatesReloadWithoutRestart(t *testing.T) {
	t.Parallel()
	files := func() tlsx.Files {
		dir := t.TempDir()
		return tlsx.Files{Cert: filepath.Join(dir, "c"), Key: filepath.Join(dir, "k"), CA: filepath.Join(dir, "ca")}
	}
	oldCA, newCA := newTestCA(t), newTestCA(t)
	sf, cf := files(), files()
	writeFiles(t, oldCA, sf, "orders")
	writeFiles(t, oldCA, cf, "billing")
	serverTLS, err := tlsx.ServerConfig(sf, false)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := tlsx.ClientConfig(cf, false)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(ServerOptions{Service: "orders", Registry: obs.NewRegistry(), RequireCertificate: true,
		AllowServices: []string{"billing"}, TLS: serverTLS})
	s.RegisterService(&probeDesc, &probeServer{seen: make(chan string, 1000)})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)

	// dial makes a new connection and returns the CA its server chains to.
	dial := func() (*x509.Certificate, error) {
		conn, err := Dial(ln.Addr().String(), ClientOptions{TLS: clientTLS})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var p peer.Peer
		if err := conn.Invoke(ctx, "/test.Probe/Check", &healthpb.HealthCheckRequest{}, new(healthpb.HealthCheckResponse), grpc.Peer(&p)); err != nil {
			return nil, err
		}
		chain := p.AuthInfo.(credentials.TLSInfo).State.VerifiedChains[0]
		return chain[len(chain)-1], nil
	}
	if ca, err := dial(); err != nil || !ca.Equal(oldCA.cert) {
		t.Fatalf("before the change: %v", err)
	}
	writeFiles(t, newCA, sf, "orders")
	writeFiles(t, newCA, cf, "billing")
	deadline := time.Now().Add(30 * time.Second) // files are looked at every few seconds
	for {
		ca, err := dial()
		if err == nil && ca.Equal(newCA.cert) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the new certificates are not in use: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, ok := newClientCreds(&tls.Config{MinVersion: tls.VersionTLS12}).Clone().(clientCreds); !ok {
		t.Fatal("Clone lost the reload")
	}
}

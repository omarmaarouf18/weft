package grpc_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	weftgrpc "github.com/omarmaarouf18/weft/drivers/grpc"
	"github.com/omarmaarouf18/weft/drivers/grpc/grpcx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func newService(t *testing.T, env map[string]string, g *weftgrpc.Driver) *service.Service {
	t.Helper()
	m := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"}
	for k, v := range env {
		m[k] = v
	}
	s, err := service.New("orders", service.WithGetenv(func(k string) string { return m[k] }),
		service.WithRegistry(obs.NewRegistry()), service.With(g))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func local(addr string) string {
	if strings.HasPrefix(addr, "[::]:") {
		return "127.0.0.1:" + strings.TrimPrefix(addr, "[::]:")
	}
	return addr
}

func TestServerStartsWhenUsed(t *testing.T) {
	g := weftgrpc.New()
	s := newService(t, nil, g)
	g.Server()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	conn, err := grpcx.Dial(local(g.Addr()), grpcx.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	res, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil || res.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("health: %v %v", res, err)
	}
}

func TestNoListenerWithoutServer(t *testing.T) {
	g := weftgrpc.New()
	s := newService(t, nil, g)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if g.Addr() != "" {
		t.Fatalf("Addr = %q, want empty when Server was never called", g.Addr())
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDialReadsTargetAddress(t *testing.T) {
	g := weftgrpc.New()
	newService(t, map[string]string{"USER_SERVICE_GRPC": "127.0.0.1:1"}, g)
	if _, err := g.Dial("payments"); err == nil || !strings.Contains(err.Error(), "PAYMENTS_GRPC is not set") {
		t.Fatalf("Dial without address = %v", err)
	}
	conn, err := g.Dial("user-service")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestAllowServicesAfterServerPanics(t *testing.T) {
	g := weftgrpc.New()
	s := newService(t, nil, g)
	defer s.Shutdown(context.Background())
	g.Server()
	defer func() {
		if recover() == nil {
			t.Fatal("a list that comes too late must not be ignored silently")
		}
	}()
	g.AllowServices("billing")
}

// In production the list given to AllowServices decides, by certificate, who
// may call the server the driver builds.
func TestAllowServicesIsEnforced(t *testing.T) {
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	write := func(name, typ string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	issue := func(name string) (cert, key string) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kd, _ := x509.MarshalECPrivateKey(k)
		return write(name+".crt", "CERTIFICATE", der), write(name+".key", "EC PRIVATE KEY", kd)
	}
	cert, key := issue("orders")
	env := map[string]string{"APP_ENV": "production", "PORT": "0", "GRPC_PORT": "0", "DRAIN_DELAY": "0s",
		"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": write("ca.crt", "CERTIFICATE", caDER)}
	g := weftgrpc.New().AllowServices("billing")
	s, err := service.New("orders", service.WithGetenv(func(k string) string { return env[k] }),
		service.WithRegistry(obs.NewRegistry()), service.WithoutBus(), service.With(g))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	type empty = grpc_health_v1.HealthCheckRequest
	g.Server().RegisterService(&ggrpc.ServiceDesc{ServiceName: "test.Service", HandlerType: (*any)(nil), Methods: []ggrpc.MethodDesc{{
		MethodName: "Method",
		Handler: func(_ any, ctx context.Context, dec func(any) error, ic ggrpc.UnaryServerInterceptor) (any, error) {
			in := new(empty)
			if err := dec(in); err != nil {
				return nil, err
			}
			return ic(ctx, in, &ggrpc.UnaryServerInfo{FullMethod: "/test.Service/Method"}, func(context.Context, any) (any, error) { return in, nil })
		},
	}}}, struct{}{})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(g.Addr())
	for name, want := range map[string]codes.Code{"billing": codes.OK, "users": codes.PermissionDenied} {
		c, k := issue(name)
		pair, err := tls.LoadX509KeyPair(c, k)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpcx.Dial("127.0.0.1:"+port, grpcx.ClientOptions{TLS: &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: roots, MinVersion: tls.VersionTLS12}})
		if err != nil {
			t.Fatal(err)
		}
		err = conn.Invoke(context.Background(), "/test.Service/Method", &empty{}, &empty{})
		if status.Code(err) != want {
			t.Errorf("%s: %v", name, err)
		}
		conn.Close()
	}
}

package grpc_test

import (
	"context"
	"strings"
	"testing"

	weftgrpc "github.com/omarmaarouf18/weft/drivers/grpc"
	"github.com/omarmaarouf18/weft/drivers/grpc/grpcx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"google.golang.org/grpc/health/grpc_health_v1"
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

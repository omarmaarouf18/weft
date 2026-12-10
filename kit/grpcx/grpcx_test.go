package grpcx

import (
	"context"
	"net"
	"testing"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// probeServer reuses the health service shape to observe server-side context.
type probeServer struct {
	healthpb.UnimplementedHealthServer
	seen chan string
	boom bool
}

func (p *probeServer) Check(ctx context.Context, _ *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	if p.boom {
		panic("kaboom")
	}
	p.seen <- httpx.RequestIDFrom(ctx)
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

var probeDesc = grpc.ServiceDesc{
	ServiceName: "test.Probe",
	HandlerType: (*healthpb.HealthServer)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "Check",
		Handler: func(srv any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
			in := new(healthpb.HealthCheckRequest)
			if err := dec(in); err != nil {
				return nil, err
			}
			info := &grpc.UnaryServerInfo{Server: srv, FullMethod: "/test.Probe/Check"}
			h := func(ctx context.Context, req any) (any, error) {
				return srv.(healthpb.HealthServer).Check(ctx, req.(*healthpb.HealthCheckRequest))
			}
			if ic == nil {
				return h(ctx, in)
			}
			return ic(ctx, in, info, h)
		},
	}},
}

func start(t *testing.T, p *probeServer, _ string) (string, *obs.Registry) {
	t.Helper()
	reg := obs.NewRegistry()
	s := NewServer(ServerOptions{Service: "svc", Registry: reg})
	s.RegisterService(&probeDesc, p)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return ln.Addr().String(), reg
}

func call(ctx context.Context, conn *grpc.ClientConn) error {
	out := new(healthpb.HealthCheckResponse)
	return conn.Invoke(ctx, "/test.Probe/Check", &healthpb.HealthCheckRequest{}, out)
}

func TestTokenRequestIDAndMetrics(t *testing.T) {
	p := &probeServer{seen: make(chan string, 1)}
	addr, reg := start(t, p, "secret-token")

	conn, _ := Dial(addr, ClientOptions{})
	defer conn.Close()

	// The health service stays reachable (orchestrator probes).
	if _, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("health without token: %v", err)
	}

	ctx := httpx.WithRequestID(context.Background(), "req-77")
	if err := call(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if got := <-p.seen; got != "req-77" {
		t.Fatalf("server saw request id %q, want req-77", got)
	}
	var sb stringsBuilder
	reg.Render(&sb)
	if !contains(sb.String(), `grpc_server_handled_total{service="svc",method="/test.Probe/Check",code="OK"} 1`) {
		t.Fatalf("metrics:\n%s", sb.String())
	}
}

func TestPanicBecomesInternal(t *testing.T) {
	addr, _ := start(t, &probeServer{boom: true}, "")
	conn, _ := Dial(addr, ClientOptions{})
	defer conn.Close()
	if err := call(context.Background(), conn); status.Code(err) != codes.Internal {
		t.Fatalf("panic: %v, want Internal", err)
	}
}

type stringsBuilder struct{ b []byte }

func (s *stringsBuilder) Write(p []byte) (int, error) { s.b = append(s.b, p...); return len(p), nil }
func (s *stringsBuilder) String() string              { return string(s.b) }

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

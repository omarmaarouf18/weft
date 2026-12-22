//go:build !nogrpc

package service

import (
	"context"
	"testing"

	"github.com/omarmaarouf18/weft/kit/grpcx"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func TestGRPCServerStartsWhenUsed(t *testing.T) {
	s := newTestService(t, map[string]string{})
	s.GRPC()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	conn, err := grpcx.Dial(local(s.GRPCAddr()), grpcx.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	res, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil || res.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("health: %v %v", res, err)
	}
}

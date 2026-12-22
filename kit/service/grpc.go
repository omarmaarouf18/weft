//go:build !nogrpc

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"github.com/omarmaarouf18/weft/kit/grpcx"
	"google.golang.org/grpc"
)

// grpcState holds the gRPC server and its listener. A service that never calls GRPC keeps both nil.
//
// The gRPC code lives in this file, and not in service.go, so that building with -tags nogrpc leaves
// google.golang.org/grpc and protobuf out of the binary (about 13 MiB and 117 packages for a service
// that does not use gRPC). Without the tag nothing changes.
type grpcState struct {
	srv *grpcx.Server
	ln  net.Listener
}

// GRPC returns the gRPC server, creating it on first use. Register services
// on it before Run; the listener starts only if this was called.
//
// Not available when the binary is built with -tags nogrpc.
func (s *Service) GRPC() *grpcx.Server {
	if s.grpc.srv == nil {
		s.grpc.srv = grpcx.NewServer(grpcx.ServerOptions{
			Service: s.Name, TLS: s.ServerTLS,
			RequireCertificate: !s.Config.Dev, DenyServices: []string{s.Config.GatewayIdentity},
			Logger: s.Log, Registry: s.Metrics,
		})
	}
	return s.grpc.srv
}

// Dial returns a gRPC connection to another service whose address is in
// <NAME>_GRPC (for example "user-service" reads USER_SERVICE_GRPC).
//
// Not available when the binary is built with -tags nogrpc.
func (s *Service) Dial(target string) (*grpc.ClientConn, error) {
	v := EnvName(target) + "_GRPC"
	addr := s.Env.String(v, "")
	if addr == "" {
		return nil, fmt.Errorf("service: %s is not set", v)
	}
	conn, err := grpcx.Dial(addr, grpcx.ClientOptions{TLS: s.ClientTLS})
	if err != nil {
		return nil, err
	}
	s.OnShutdown(func(context.Context) error { return conn.Close() })
	return conn, nil
}

// GRPCAddr is the bound gRPC address, or "". It is always "" when the binary is built with
// -tags nogrpc.
func (s *Service) GRPCAddr() string {
	if s.grpc.ln == nil {
		return ""
	}
	return s.grpc.ln.Addr().String()
}

// startGRPC opens the gRPC listener when GRPC was called.
func (s *Service) startGRPC() error {
	if s.grpc.srv == nil {
		return nil
	}
	gl, err := net.Listen("tcp", s.Config.GRPCAddr)
	if err != nil {
		return fmt.Errorf("service: listen %s: %w", s.Config.GRPCAddr, err)
	}
	s.grpc.ln = gl
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.grpc.srv.Serve(gl); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			s.serveErr <- fmt.Errorf("grpc: %w", err)
		}
	}()
	s.Log.Info("grpc listening", slog.String("addr", gl.Addr().String()))
	return nil
}

// stopGRPC fails the gRPC health check, then drains until ctx ends and stops the rest.
func (s *Service) stopGRPC(ctx context.Context) {
	if s.grpc.srv == nil {
		return
	}
	s.grpc.srv.Health.Shutdown()
	done := make(chan struct{})
	go func() { s.grpc.srv.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		s.grpc.srv.Stop()
	}
}

// Package grpc gives a service a gRPC server and gRPC clients that follow
// the kit's rules: mutual TLS and certificate identity outside dev, request
// ids and trace context, panic recovery, metrics and the standard health
// service. It lives in its own module so a service that does not use gRPC
// links neither google.golang.org/grpc nor protobuf (about 11.6 MiB).
//
//	g := grpc.New()
//	service.Main("orders", func(s *service.Service) error {
//		pb.RegisterOrdersServer(g.Server(), impl)  // the listener starts only if Server was called
//		conn, err := g.Dial("user-service")       // reads USER_SERVICE_GRPC
//		...
//	}, service.With(g))
//
// Environment: GRPC_PORT (default 9090) and <NAME>_GRPC for each Dial target.
package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"

	"github.com/omarmaarouf18/weft/drivers/grpc/grpcx"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/service"
	ggrpc "google.golang.org/grpc"
)

// Driver is the gRPC driver. Build it with New and pass it to service.With.
type Driver struct {
	mu    sync.Mutex
	addr  string
	allow *[]string // AllowServices; a pointer keeps Driver comparable (v1 API)
	s     *service.Service
	srv   *grpcx.Server
	ln    net.Listener
	done  chan struct{}
}

// New returns the gRPC driver.
func New() *Driver { return &Driver{} }

// AllowServices names the only services (certificate names) that may call
// this server; without it any service of the internal CA may, except the
// gateway. It is what Service.ServicesOnly(allow...) is for HTTP routes. Call
// it before Server; it returns d so it can follow New:
//
//	g := grpc.New().AllowServices("billing", "shipping")
//
// Outside dev only: in dev a caller without a certificate is let through.
func (d *Driver) AllowServices(names ...string) *Driver {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.srv != nil {
		panic("grpc: AllowServices called after Server: the server was already built without it")
	}
	if d.allow == nil {
		d.allow = new([]string)
	}
	*d.allow = append(*d.allow, names...)
	return d
}

// Name implements service.Driver.
func (d *Driver) Name() string { return "grpc" }

// Configure implements service.Driver.
func (d *Driver) Configure(_ *config.Env, cfg service.Config) {
	d.addr = cfg.GRPCAddr
}

// Open implements service.Driver. Nothing connects here: the server is
// created by Server and its listener opens in Start.
func (d *Driver) Open(_ context.Context, s *service.Service) error {
	d.s = s
	return nil
}

// Server returns the gRPC server, creating it on first use. Register gRPC
// services on it in the setup function given to service.Main (after Open);
// the listener starts only if Server was called.
func (d *Driver) Server() *grpcx.Server {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.s == nil {
		panic("grpc: Server called before the service opened its drivers; call it from the setup function")
	}
	if d.srv == nil {
		s := d.s
		var allow []string
		if d.allow != nil {
			allow = *d.allow
		}
		d.srv = grpcx.NewServer(grpcx.ServerOptions{
			Service: s.Name, TLS: s.ServerTLS,
			RequireCertificate: !s.Config.Dev, AllowServices: allow, DenyServices: []string{s.Config.GatewayIdentity},
			Logger: s.Log, Registry: s.Metrics,
		})
	}
	return d.srv
}

// Dial returns a gRPC connection to another service whose address is in
// <NAME>_GRPC (for example "user-service" reads USER_SERVICE_GRPC). The
// connection uses the service's client certificate and closes at shutdown.
func (d *Driver) Dial(target string) (*ggrpc.ClientConn, error) {
	if d.s == nil {
		return nil, errors.New("grpc: Dial called before the service opened its drivers; call it from the setup function")
	}
	v := service.EnvName(target) + "_GRPC"
	addr := d.s.Env.String(v, "")
	if addr == "" {
		return nil, fmt.Errorf("grpc: %s is not set", v)
	}
	conn, err := grpcx.Dial(addr, grpcx.ClientOptions{TLS: d.s.ClientTLS})
	if err != nil {
		return nil, err
	}
	d.s.OnShutdown(func(context.Context) error { return conn.Close() })
	return conn, nil
}

// Addr is the bound gRPC address, or "" when the listener is not open.
func (d *Driver) Addr() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ln == nil {
		return ""
	}
	return d.ln.Addr().String()
}

// Start implements service.Listener: it opens GRPC_PORT when Server was
// called and serves until Stop.
func (d *Driver) Start(s *service.Service, fail func(error)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.srv == nil {
		return nil
	}
	ln, err := net.Listen("tcp", d.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", d.addr, err)
	}
	d.ln = ln
	d.done = make(chan struct{})
	srv, done := d.srv, d.done
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, ggrpc.ErrServerStopped) {
			fail(fmt.Errorf("grpc: %w", err))
		}
	}()
	s.Log.Info("grpc listening", slog.String("addr", ln.Addr().String()))
	return nil
}

// Stop implements service.Listener: the health check fails first, then
// in-flight calls drain until ctx ends, then the rest are cut.
func (d *Driver) Stop(ctx context.Context) {
	d.mu.Lock()
	srv, done := d.srv, d.done
	d.mu.Unlock()
	if srv == nil || done == nil {
		return
	}
	srv.Health.Shutdown()
	stopped := make(chan struct{})
	go func() { srv.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-ctx.Done():
		srv.Stop()
	}
	<-done
}

var (
	_ service.Driver   = (*Driver)(nil)
	_ service.Listener = (*Driver)(nil)
)

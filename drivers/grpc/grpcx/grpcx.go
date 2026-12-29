// Package grpcx builds gRPC servers and clients that follow the same rules
// as the HTTP side: mutual TLS outside dev and certificate service identity,
// request-id and trace propagation, panic recovery, metrics, and a standard
// health service.
//
//	srv := grpcx.NewServer(grpcx.ServerOptions{Service: "orders", TLS: tlsCfg})
//	pb.RegisterOrdersServer(srv.Server, impl)
//
//	conn, _ := grpcx.Dial("orders:9090", grpcx.ClientOptions{TLS: clientTLS})
//	client := pb.NewOrdersClient(conn)
package grpcx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/tlsx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	mdRequestID = "x-request-id"
	tracerName  = "github.com/omarmaarouf18/weft/drivers/grpc/grpcx"
)

// ServerOptions configures NewServer.
type ServerOptions struct {
	Service string
	// TLS from tlsx.ServerConfig; nil serves plaintext (dev only).
	TLS *tls.Config
	// AllowServices lists the services (certificate names, see
	// tlsx.PeerName) that may call; empty means any verified peer except
	// those in DenyServices.
	AllowServices []string
	DenyServices  []string
	// RequireCertificate refuses peers without a verified client
	// certificate (outside dev).
	RequireCertificate bool
	Logger             *slog.Logger
	Registry           *obs.Registry
	Extra              []grpc.ServerOption
}

// Server is a grpc.Server plus its health service.
type Server struct {
	*grpc.Server
	Health *health.Server
}

// NewServer builds a server with the kit interceptors and registers the
// standard grpc.health.v1 service (status SERVING).
func NewServer(o ServerOptions) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Registry == nil {
		o.Registry = obs.Default
	}
	m := newServerMetrics(o.Registry)
	ic := &interceptors{o: o, m: m}
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(ic.unary),
		grpc.ChainStreamInterceptor(ic.stream),
	}
	if o.TLS != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsx.Listening(o.TLS, "h2"))))
	}
	opts = append(opts, o.Extra...)
	s := grpc.NewServer(opts...)
	hs := health.NewServer()
	healthpb.RegisterHealthServer(s, hs)
	return &Server{Server: s, Health: hs}
}

type serverMetrics struct {
	handled  *obs.CounterVec
	duration *obs.HistogramVec
}

func newServerMetrics(r *obs.Registry) *serverMetrics {
	return &serverMetrics{
		handled:  r.NewCounter("grpc_server_handled_total", "gRPC calls by service, method and status code.", "service", "method", "code"),
		duration: r.NewHistogram("grpc_server_handling_seconds", "gRPC call latency.", nil, "service", "method"),
	}
}

type interceptors struct {
	o ServerOptions
	m *serverMetrics
}

func (ic *interceptors) authorize(ctx context.Context, method string) error {
	if strings.HasPrefix(method, "/grpc.health.v1.Health/") {
		return nil
	}
	if name := peerName(ctx); name != "" {
		if slices.Contains(ic.o.AllowServices, name) || (len(ic.o.AllowServices) == 0 && !slices.Contains(ic.o.DenyServices, name)) {
			return nil
		}
		return status.Error(grpccodes.PermissionDenied, "permission denied")
	}
	if ic.o.RequireCertificate {
		return status.Error(grpccodes.Unauthenticated, "unauthenticated")
	}
	return nil
}

// begin extracts propagation data, starts the server span and stores the
// request id.
func (ic *interceptors) begin(ctx context.Context, method string) (context.Context, trace.Span) {
	md, _ := metadata.FromIncomingContext(ctx)
	ctx = otel.GetTextMapPropagator().Extract(ctx, mdCarrier(md))
	if id := first(md, mdRequestID); id != "" {
		ctx = httpx.WithRequestID(ctx, id)
	}
	return otel.Tracer(tracerName).Start(ctx, strings.TrimPrefix(method, "/"),
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("rpc.system", "grpc"), attribute.String("rpc.method", method)))
}

func (ic *interceptors) finish(span trace.Span, method string, start time.Time, err error) {
	code := status.Code(err)
	ic.m.handled.Inc(ic.o.Service, method, code.String())
	ic.m.duration.Observe(time.Since(start).Seconds(), ic.o.Service, method)
	span.SetAttributes(attribute.String("rpc.grpc.status_code", code.String()))
	if err != nil && code != grpccodes.NotFound && code != grpccodes.InvalidArgument && code != grpccodes.AlreadyExists {
		span.SetStatus(codes.Error, code.String())
	}
	span.End()
}

func (ic *interceptors) recovered(ctx context.Context, method string, r any) error {
	ic.o.Logger.Error("grpc handler panic", slog.String("method", method),
		slog.String("request_id", httpx.RequestIDFrom(ctx)), slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
	return status.Error(grpccodes.Internal, "internal error")
}

func (ic *interceptors) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	start := time.Now()
	ctx, span := ic.begin(ctx, info.FullMethod)
	defer func() {
		if r := recover(); r != nil {
			err = ic.recovered(ctx, info.FullMethod, r)
		}
		ic.finish(span, info.FullMethod, start, err)
	}()
	if err = ic.authorize(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

type wrappedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w *wrappedStream) Context() context.Context { return w.ctx }

func (ic *interceptors) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	start := time.Now()
	ctx, span := ic.begin(ss.Context(), info.FullMethod)
	defer func() {
		if r := recover(); r != nil {
			err = ic.recovered(ctx, info.FullMethod, r)
		}
		ic.finish(span, info.FullMethod, start, err)
	}()
	if err = ic.authorize(ctx, info.FullMethod); err != nil {
		return err
	}
	return handler(srv, &wrappedStream{ServerStream: ss, ctx: ctx})
}

// ClientOptions configures Dial.
type ClientOptions struct {
	// TLS from tlsx.ClientConfig; nil dials plaintext (dev only).
	TLS *tls.Config
	// DefaultTimeout applies to unary calls whose context has no deadline
	// (default 10s).
	DefaultTimeout time.Duration
	// MaxRetries for calls failing with UNAVAILABLE (default 2). gRPC only
	// retries when it knows the request did not reach the server, so this is
	// safe for non-idempotent methods.
	MaxRetries int
	Extra      []grpc.DialOption
}

// Dial creates a client connection to target (host:port or a dns:/// URI).
// The connection is lazy: it connects on first use and reconnects on its own.
func Dial(target string, o ClientOptions) (*grpc.ClientConn, error) {
	if target == "" {
		return nil, errors.New("grpcx: target is required")
	}
	if o.DefaultTimeout <= 0 {
		o.DefaultTimeout = 10 * time.Second
	}
	if o.MaxRetries == 0 {
		o.MaxRetries = 2
	}
	creds := insecure.NewCredentials()
	if o.TLS != nil {
		creds = newClientCreds(o.TLS)
	}
	retry := fmt.Sprintf(`{"methodConfig":[{"name":[{}],"retryPolicy":{"maxAttempts":%d,"initialBackoff":"0.1s","maxBackoff":"1s","backoffMultiplier":2,"retryableStatusCodes":["UNAVAILABLE"]}}]}`, o.MaxRetries+1)
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultServiceConfig(retry),
		grpc.WithChainUnaryInterceptor(clientUnary(o)),
		grpc.WithChainStreamInterceptor(clientStream(o)),
	}
	opts = append(opts, o.Extra...)
	return grpc.NewClient(target, opts...)
}

func outgoing(ctx context.Context, method string, o ClientOptions) (context.Context, trace.Span) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, strings.TrimPrefix(method, "/"),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("rpc.system", "grpc"), attribute.String("rpc.method", method)))
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.MD{}
	} else {
		md = md.Copy()
	}
	otel.GetTextMapPropagator().Inject(ctx, mdCarrier(md))
	if id := httpx.RequestIDFrom(ctx); id != "" {
		md.Set(mdRequestID, id)
	}
	return metadata.NewOutgoingContext(ctx, md), span
}

func endClient(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, status.Code(err).String())
	}
	span.SetAttributes(attribute.String("rpc.grpc.status_code", status.Code(err).String()))
	span.End()
}

func clientUnary(o ClientOptions) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, o.DefaultTimeout)
			defer cancel()
		}
		ctx, span := outgoing(ctx, method, o)
		err := invoker(ctx, method, req, reply, cc, opts...)
		endClient(span, err)
		return err
	}
}

func clientStream(o ClientOptions) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		ctx, span := outgoing(ctx, method, o)
		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			endClient(span, err)
			return nil, err
		}
		// The span covers stream setup; long-lived streams are not held open
		// in tracing backends.
		endClient(span, nil)
		return cs, nil
	}
}

// mdCarrier adapts gRPC metadata to the OpenTelemetry propagator.
type mdCarrier metadata.MD

func (c mdCarrier) Get(key string) string { return first(metadata.MD(c), key) }
func (c mdCarrier) Set(key, value string) { metadata.MD(c).Set(key, value) }
func (c mdCarrier) Keys() []string {
	out := make([]string, 0, len(c))
	for k := range c {
		out = append(out, k)
	}
	return out
}

var _ propagation.TextMapCarrier = mdCarrier(nil)

func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

// peerName is the caller's verified certificate name, or "".
func peerName(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return ""
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return ""
	}
	return tlsx.PeerName(&info.State)
}

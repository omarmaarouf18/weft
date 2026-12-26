// Package service turns a few lines into a production-shaped microservice.
//
//	func main() {
//	    service.Main("orders", func(s *service.Service) error {
//	        s.HandleFunc("GET /orders/{id}", getOrder)
//	        return s.Subscribe("users.deleted", onUserDeleted)
//	    })
//	}
//
// The kit then provides, from the environment (see Config):
//   - structured logging, request ids, panic recovery, security headers,
//     body size limits
//   - /healthz, /readyz (with each driver's checks) and /metrics
//   - trace propagation over HTTP and the bus when drivers/otlp is used
//   - the drivers given to With (databases, caches, brokers), connected at
//     start-up and closed at shutdown, and the capabilities they provide:
//     event bus, key-value store, pub/sub, rate-limit store
//   - mTLS on every listener and outbound call outside dev
//   - a gRPC server and clients through drivers/grpc
//   - graceful shutdown on SIGINT/SIGTERM
package service

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/logx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// Service is a running microservice and the dependencies the kit wired.
type Service struct {
	Name    string
	Config  Config
	Env     *config.Env
	Log     *slog.Logger
	Health  *obs.Health
	Metrics *obs.Registry
	Audit   *httpx.Auditor

	// Bus carries durable events. A driver provides it (drivers/redis: Redis
	// Streams). Outside dev a service without one does not start, because the
	// in-process bus would lose every event on restart and never reach other
	// instances; WithoutBus opts a service that neither publishes nor
	// subscribes out (its Bus then fails every call with ErrNoBus). In dev
	// the in-process bus stands in, with a warning.
	Bus bus.Bus
	// KV, PubSub and Limits come from drivers (With). In dev a missing one
	// is an in-process stand-in; outside dev it stays nil and its users
	// fail closed or stay local: jwt refuses to start without KV, rate
	// limiters deny without Limits, ws delivers on this instance only
	// without PubSub.
	KV     kv.Store
	PubSub pubsub.PubSub
	Limits ratelimit.Store

	ServerTLS *tls.Config
	ClientTLS *tls.Config

	mux        *http.ServeMux
	middleware []httpx.Middleware
	httpSrv    *http.Server
	httpLn     net.Listener
	adminSrv   *http.Server
	adminLn    net.Listener
	ctx        context.Context
	cancel     context.CancelFunc
	drainers   []func()
	closers    []func(context.Context) error
	wg         sync.WaitGroup
	serveErr   chan error
	httpMetric *obs.HTTPMetrics
	opts       options
	providers  map[string]string
}

type options struct {
	getenv    func(string) string
	registry  *obs.Registry
	largeBody []string
	public    bool
	internal  string // PublicListener: the name whose callers get the mesh certificate
	bodyLimit func(path string) int64
	checks    []func(*config.Env, Config)
	behindGW  bool
	noBus     bool
	drivers   []Driver
}

// Option configures New.
type Option func(*options)

// WithGetenv reads configuration from fn instead of the process environment.
func WithGetenv(fn func(string) string) Option { return func(o *options) { o.getenv = fn } }

// WithRegistry uses r for metrics instead of obs.Default (tests).
func WithRegistry(r *obs.Registry) Option { return func(o *options) { o.registry = r } }

// PublicListener marks the HTTP listener as internet-facing (the API
// gateway): browsers cannot present client certificates, so instead of mTLS
// it serves TLS with PUBLIC_TLS_CERT_PATH/PUBLIC_TLS_KEY_PATH, or plain HTTP
// behind a TLS-terminating proxy (Caddy, a load balancer). Outbound calls
// keep the normal mTLS policy.
func PublicListener() Option { return func(o *options) { o.public = true } }

// WithInternalIdentity gives a PublicListener a second identity. Callers that
// dial name (SNI; for the API gateway "api-gateway", the name the reviewer
// console and auth-service use) are served the mesh certificate, TLS_CERT_PATH,
// and may present a client certificate that chains to TLS_CA_PATH, so
// ServicesOnly works on the public listener; everyone else, the edge proxy
// included, gets the PUBLIC_TLS_* certificate and presents nothing. Client
// certificates stay optional. Outside dev PUBLIC_TLS_CERT_PATH and
// PUBLIC_TLS_KEY_PATH are then required: the edge proxy calls over https.
// Without PublicListener it has no effect.
func WithInternalIdentity(name string) Option { return func(o *options) { o.internal = name } }

// WithBodyLimit decides the request body limit from the request path, for a
// rule that is not a prefix (for example "10 MiB when the path contains
// /upload"). It replaces the default limit and WithLargeBodies; return a
// value <= 0 for the default 1 MiB.
func WithBodyLimit(limit func(path string) int64) Option {
	return func(o *options) { o.bodyLimit = limit }
}

// WithConfigCheck adds a check of the service's own configuration to the ones
// New and -check-env run (the shared configuration, the TLS files, the
// drivers). fn reads variables from env and reports a problem with
// env.Check; it must not connect to anything. Run the same function from
// setup, or read the same variables there, so what -check-env accepts is what
// start-up accepts.
func WithConfigCheck(fn func(env *config.Env, cfg Config)) Option {
	return func(o *options) { o.checks = append(o.checks, fn) }
}

// BehindGateway declares that public traffic reaches this service only
// through the API gateway: every route except /internal/ (guarded with
// ServicesOnly instead) and the probes must come from the certificate named
// GATEWAY_IDENTITY (default "gateway"). In dev (APP_ENV=local|test),
// without TLS, the service can also be called directly.
func BehindGateway() Option { return func(o *options) { o.behindGW = true } }

// WithoutBus declares that the service neither publishes nor subscribes (the
// API gateway), so it needs no event bus driver. Outside dev a service
// without a bus driver refuses to start unless it says so with this option;
// with it, Service.Bus returns ErrNoBus from every call instead of
// silently dropping events into an in-process bus.
func WithoutBus() Option { return func(o *options) { o.noBus = true } }

// WithLargeBodies lets requests under these path prefixes carry up to 10 MiB
// (the default limit is 1 MiB).
func WithLargeBodies(prefixes ...string) Option {
	return func(o *options) { o.largeBody = append(o.largeBody, prefixes...) }
}

// New loads configuration, connects dependencies and returns the service
// ready for routes. Every configuration problem is reported at once.
func New(name string, opts ...Option) (*Service, error) {
	o := newOptions(opts)
	env, cfg, serverTLS, clientTLS, err := prepare(name, o)
	if err != nil {
		return nil, err
	}

	logger := logx.New(logx.Options{Service: name, Dev: cfg.Dev, Level: cfg.LogLevel})
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		Name: name, Config: cfg, Env: env, Log: logger,
		Health: obs.NewHealth(2 * time.Second), Metrics: o.registry,
		Audit:     httpx.NewAuditor(name),
		ServerTLS: serverTLS, ClientTLS: clientTLS,
		mux: http.NewServeMux(), ctx: ctx, cancel: cancel, opts: o,
		serveErr:   make(chan error, 2),
		httpMetric: obs.NewHTTPMetrics(o.registry),
	}

	if o.behindGW {
		s.middleware = append(s.middleware, auth.FromGateway(auth.GatewayOptions{
			Identity: cfg.GatewayIdentity, RequireCertificate: !cfg.Dev,
			Skip: []string{"/internal/"},
		}))
	}

	for _, d := range o.drivers {
		if err := d.Open(ctx, s); err != nil {
			s.shutdownDeps(context.Background())
			cancel()
			return nil, fmt.Errorf("service: driver %s: %w", d.Name(), err)
		}
	}

	switch {
	case s.Bus != nil:
	case o.noBus:
		s.Bus = noBus{}
	case cfg.Dev:
		s.Bus = bus.NewMemory()
		logger.Warn("dev: no driver provides the event bus, using the in-process bus (single instance, messages lost on restart)")
	default:
		// prepare already refused a configuration no driver can serve; this
		// is a driver that declared a bus (or could not say) and then did
		// not provide one.
		s.shutdownDeps(context.Background())
		cancel()
		return nil, errNoBusDriver
	}
	s.Bus = bus.Instrument(s.Bus, o.registry, name)
	if cfg.Dev {
		// Dev only: stand in for missing shared state so a service runs and
		// tests with no infrastructure. Outside dev a missing capability
		// stays nil and its users fail closed.
		var missing []string
		if s.KV == nil {
			s.KV, missing = kv.NewMemory(kv.MemoryOptions{}), append(missing, "kv")
		}
		if s.PubSub == nil {
			s.PubSub, missing = pubsub.NewMemory(pubsub.MemoryOptions{}), append(missing, "pubsub")
		}
		if s.Limits == nil {
			s.Limits, missing = ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{}), append(missing, "ratelimit")
		}
		if len(missing) > 0 {
			logger.Warn("dev: in-process stand-ins for capabilities no driver provides", slog.Any("capabilities", missing))
		}
	}
	return s, nil
}

func newOptions(opts []Option) options {
	o := options{getenv: os.Getenv, registry: obs.Default}
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

// prepare is everything New can check without connecting to anything: the
// shared configuration, the TLS files (read and parsed, so a missing or
// mismatched certificate fails here), every driver's Configure, and whether
// outside dev some driver can provide the event bus. All problems are
// returned together. -check-env runs exactly this, so it reports what New
// would refuse before a single connection is made.
func prepare(name string, o options) (*config.Env, Config, *tls.Config, *tls.Config, error) {
	env := config.New(o.getenv)
	cfg := LoadConfig(name, env)
	var serverTLS *tls.Config
	var err error
	if o.public {
		pub := tlsx.Files{Cert: env.String("PUBLIC_TLS_CERT_PATH", ""), Key: env.String("PUBLIC_TLS_KEY_PATH", "")}
		serverTLS, err = tlsx.ServerConfig(pub, true)
		env.Check(err)
		if o.internal != "" && err == nil {
			serverTLS = twoIdentities(env, cfg, serverTLS, o.internal)
		}
	} else {
		serverTLS, err = tlsx.ServerConfig(cfg.TLS, cfg.Dev)
		env.Check(err)
	}
	clientTLS, err := tlsx.ClientConfig(cfg.TLS, cfg.Dev)
	env.Check(err)
	seen := map[string]bool{}
	for _, d := range o.drivers {
		if seen[d.Name()] {
			env.Check(fmt.Errorf("service: driver %s given twice", d.Name()))
		}
		seen[d.Name()] = true
		d.Configure(env, cfg)
	}
	if !cfg.Dev && !o.noBus && !busMayBeProvided(o.drivers) {
		env.Check(errNoBusDriver)
	}
	for _, check := range o.checks {
		check(env, cfg)
	}
	if err := env.Err(); err != nil {
		return nil, Config{}, nil, nil, err
	}
	return env, cfg, serverTLS, clientTLS, nil
}

// twoIdentities adds the mesh certificate to a public listener (see
// WithInternalIdentity). Problems go to env.
func twoIdentities(env *config.Env, cfg Config, external *tls.Config, name string) *tls.Config {
	if external == nil {
		if !cfg.Dev {
			env.Check(errors.New("config: PUBLIC_TLS_CERT_PATH and PUBLIC_TLS_KEY_PATH are required (the external certificate the edge proxy verifies)"))
		}
		return nil
	}
	internal, err := tlsx.ServerConfig(cfg.TLS, cfg.Dev)
	if err != nil {
		env.Check(err)
		return external
	}
	if internal == nil { // dev without the mesh pair: the external certificate for everyone
		return external
	}
	both, err := tlsx.TwoIdentities(external, internal, name)
	if err != nil {
		env.Check(err)
		return external
	}
	return both
}

// Context is cancelled when the service starts shutting down.
func (s *Service) Context() context.Context { return s.ctx }

// Handle registers h for a ServeMux pattern such as "GET /orders/{id}".
//
// Outside dev a pattern under /internal/ also requires a caller with a
// certificate from the internal CA, even when ServicesOnly was forgotten: on
// a PublicListener such a route would otherwise answer the internet. It is a
// floor, not a replacement: only ServicesOnly refuses the gateway and names
// the services that may call.
func (s *Service) Handle(pattern string, h http.Handler) {
	if !s.Config.Dev && internalPattern(pattern) {
		h = auth.ServicesOnly(auth.ServiceOptions{})(h)
	}
	s.mux.Handle(pattern, h)
}

// HandleFunc registers f for pattern, as Handle does.
func (s *Service) HandleFunc(pattern string, f http.HandlerFunc) { s.Handle(pattern, f) }

// internalPattern reports whether a ServeMux pattern ("[METHOD ][HOST]/PATH")
// is under /internal/.
func internalPattern(pattern string) bool {
	i := strings.Index(pattern, "/")
	return i >= 0 && strings.HasPrefix(pattern[i:], "/internal/")
}

// Use appends middleware that wraps every route (after the kit's own).
func (s *Service) Use(mw ...httpx.Middleware) { s.middleware = append(s.middleware, mw...) }

// Client returns an HTTP client for another service whose base URL is in
// <NAME>_URL (for example "user-service" reads USER_SERVICE_URL).
func (s *Service) Client(target string, opts ...func(*svcclient.Options)) (*svcclient.Client, error) {
	v := EnvName(target) + "_URL"
	base := s.Env.String(v, "")
	if base == "" {
		return nil, fmt.Errorf("service: %s is not set", v)
	}
	o := svcclient.Options{Name: target, BaseURL: base, TLS: s.ClientTLS}
	for _, fn := range opts {
		fn(&o)
	}
	return svcclient.New(o)
}

// Subscribe consumes topic with this service's name as the consumer group,
// so every instance of the service shares the work.
func (s *Service) Subscribe(topic string, h bus.Handler, opts ...bus.SubscribeOption) error {
	return s.Bus.Subscribe(s.ctx, topic, s.Name, h, opts...)
}

// Publish marshals v as JSON and publishes it to topic.
func (s *Service) Publish(ctx context.Context, topic string, v any, opts ...bus.PublishOption) (string, error) {
	return bus.PublishJSON(ctx, s.Bus, topic, v, opts...)
}

// OnDrain registers fn to run when the HTTP listener stops accepting, while
// Shutdown waits for the responses still being written. A service with
// responses that never end by themselves (Server-Sent Events) ends them here;
// otherwise each of them holds the shutdown until its timeout. fn must not
// block and may run at the same time as other drain functions. Register it
// before Start; close what the requests in flight still use in OnShutdown.
func (s *Service) OnDrain(fn func()) { s.drainers = append(s.drainers, fn) }

// OnShutdown registers fn to run during shutdown, after listeners stop, in
// reverse registration order.
func (s *Service) OnShutdown(fn func(ctx context.Context) error) {
	s.closers = append(s.closers, fn)
}

// Handler is the full HTTP handler (kit middleware + routes). Useful for
// tests with httptest.
func (s *Service) Handler() http.Handler {
	root := http.NewServeMux()
	root.Handle("GET /healthz", s.Health.Live())
	if !s.opts.public {
		// An internet-facing listener never exposes readiness details or
		// metrics; those move to the admin listener (AdminHandler).
		root.Handle("GET /readyz", s.Health.Ready())
		root.Handle("GET /metrics", s.Metrics.Handler())
	}
	inner := httpx.Chain(s.mux, s.middleware...)
	root.Handle("/", inner)
	// Recover sits inside the metrics layer so a recovered panic is counted
	// as the 500 it becomes.
	return httpx.Chain(root,
		httpx.RequestID(),
		httpx.SecurityHeaders(),
		s.httpMetric.Middleware(s.Name),
		httpx.Recover(s.Log),
		s.bodyLimit(),
	)
}

// bodyLimit is the request body limit middleware of this service.
func (s *Service) bodyLimit() httpx.Middleware {
	if s.opts.bodyLimit != nil {
		return httpx.MaxBytesBy(s.opts.bodyLimit)
	}
	return httpx.MaxBytes(1<<20, 10<<20, s.opts.largeBody...)
}

// AdminHandler serves /healthz, /readyz and /metrics for an internet-facing
// service, on ADMIN_PORT (default 9100), which must stay on the internal
// network.
func (s *Service) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", s.Health.Live())
	mux.Handle("GET /readyz", s.Health.Ready())
	mux.Handle("GET /metrics", s.Metrics.Handler())
	return mux
}

func (s *Service) newHTTPServer(h http.Handler, tlsCfg *tls.Config) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		// Bounds slow uploads (slowloris on the body). WebSocket and SSE
		// connections are unaffected once hijacked or streaming responses.
		// Clients that stop reading the response are bounded by guard.
		ReadTimeout:    s.Config.ReadTimeout,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
		TLSConfig:      tlsCfg,
		ErrorLog:       slog.NewLogLogger(s.Log.Handler(), slog.LevelWarn),
	}
}

// Start opens the listeners and serves in the background.
func (s *Service) Start() error {
	ln, err := net.Listen("tcp", s.Config.HTTPAddr)
	if err != nil {
		return fmt.Errorf("service: listen %s: %w", s.Config.HTTPAddr, err)
	}
	ln = guard(ln, s.Config.WriteTimeout, s.Config.MaxConnections)
	s.httpLn = ln
	s.httpSrv = s.newHTTPServer(s.Handler(), s.ServerTLS)
	for _, fn := range s.drainers {
		s.httpSrv.RegisterOnShutdown(fn)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var err error
		if s.ServerTLS != nil {
			err = s.httpSrv.ServeTLS(ln, "", "")
		} else {
			err = s.httpSrv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr <- fmt.Errorf("http: %w", err)
		}
	}()
	transport := "plain"
	if s.ServerTLS != nil {
		transport = "tls"
		if s.ServerTLS.ClientAuth == tls.RequireAndVerifyClientCert {
			transport = "mtls"
		}
	}
	s.Log.Info("http listening", slog.String("addr", ln.Addr().String()), slog.String("transport", transport))

	if s.opts.public {
		// The admin listener is internal: it uses the service's own mTLS
		// policy, never the public certificate.
		internalTLS, err := tlsx.ServerConfig(s.Config.TLS, s.Config.Dev)
		if err != nil {
			_ = s.httpSrv.Close()
			return err
		}
		al, err := net.Listen("tcp", s.Config.AdminAddr)
		if err != nil {
			_ = s.httpSrv.Close()
			return fmt.Errorf("service: listen %s: %w", s.Config.AdminAddr, err)
		}
		al = guard(al, s.Config.WriteTimeout, 0) // never refuse a probe
		s.adminLn = al
		s.adminSrv = s.newHTTPServer(s.AdminHandler(), internalTLS)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			var err error
			if internalTLS != nil {
				err = s.adminSrv.ServeTLS(al, "", "")
			} else {
				err = s.adminSrv.Serve(al)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.serveErr <- fmt.Errorf("admin: %w", err)
			}
		}()
		s.Log.Info("admin listening (probes, metrics)", slog.String("addr", al.Addr().String()))
	}

	for i, d := range s.opts.drivers {
		l, ok := d.(Listener)
		if !ok {
			continue
		}
		if err := l.Start(s, s.fail); err != nil {
			for _, started := range s.opts.drivers[:i] {
				if sl, ok := started.(Listener); ok {
					sl.Stop(context.Background())
				}
			}
			_ = s.httpSrv.Close()
			if s.adminSrv != nil {
				_ = s.adminSrv.Close()
			}
			return fmt.Errorf("service: start %s: %w", d.Name(), err)
		}
	}
	return nil
}

// fail reports a listener failure; Run then shuts the service down. Only the
// first failure is kept.
func (s *Service) fail(err error) {
	select {
	case s.serveErr <- err:
	default:
	}
}

// Addr is the bound HTTP address (useful with PORT=0 in tests).
func (s *Service) Addr() string {
	if s.httpLn == nil {
		return ""
	}
	return s.httpLn.Addr().String()
}

// AdminAddr is the bound admin address (public services only), or "".
func (s *Service) AdminAddr() string {
	if s.adminLn == nil {
		return ""
	}
	return s.adminLn.Addr().String()
}

// Shutdown drains and stops the service: readiness fails, the drain delay
// passes, listeners stop accepting and wait for in-flight work, consumers
// stop and wait for running bus handlers, and dependencies close. When ctx
// ends first, the handlers still running are cancelled and their messages
// redelivered later.
func (s *Service) Shutdown(ctx context.Context) error {
	s.Health.Drain()
	if s.Config.DrainDelay > 0 {
		select {
		case <-time.After(s.Config.DrainDelay):
		case <-ctx.Done():
		}
	}
	var errs []error
	if s.httpSrv != nil {
		if err := s.httpSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.adminSrv != nil {
		if err := s.adminSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	for _, d := range s.opts.drivers {
		if l, ok := d.(Listener); ok {
			l.Stop(ctx)
		}
	}
	s.cancel()
	if s.Bus != nil {
		// Running handlers get what is left of ctx to finish.
		if err := bus.Drain(ctx, s.Bus); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, s.shutdownDeps(ctx)...)
	s.Audit.Close(ctx)
	s.wg.Wait()
	return errors.Join(errs...)
}

func (s *Service) shutdownDeps(ctx context.Context) []error {
	var errs []error
	for i := len(s.closers) - 1; i >= 0; i-- {
		if err := s.closers[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	s.closers = nil
	return errs
}

// Run starts the service and blocks until SIGINT/SIGTERM or a listener
// failure, then shuts down gracefully.
func (s *Service) Run() error {
	if err := s.Start(); err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	var runErr error
	select {
	case got := <-sig:
		s.Log.Info("shutting down", slog.String("signal", got.String()))
	case runErr = <-s.serveErr:
		s.Log.Error("listener failed, shutting down", slog.String("error", runErr.Error()))
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.Config.ShutdownTimeout)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		s.Log.Error("shutdown incomplete", slog.String("error", err.Error()))
	}
	s.Log.Info("stopped")
	return runErr
}

// probe calls /healthz of the service running in this container. It reads
// only PORT and whether TLS files are configured; it is the container health
// check, so it must work without the service's other dependencies. public
// says the service was built with PublicListener: it then follows the same
// rule as New, so only PUBLIC_TLS_CERT_PATH makes its listener TLS and
// TLS_* files (outbound mTLS only) never do; a plain public listener is
// probed over plain HTTP.
func probe(public bool) int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		fmt.Fprintln(os.Stderr, "healthcheck: PORT must be a number between 1 and 65535")
		return 1
	}
	scheme := "http"
	tr := &http.Transport{}
	files := tlsx.Files{Cert: os.Getenv("TLS_CERT_PATH"), Key: os.Getenv("TLS_KEY_PATH"), CA: os.Getenv("TLS_CA_PATH")}
	if public {
		if os.Getenv("PUBLIC_TLS_CERT_PATH") != "" {
			scheme = "https"
			// #nosec G402 -- loopback probe of this same process; the certificate
			// names the public host, not localhost.
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
		}
	} else if mode, _ := files.Mode(); mode != tlsx.Plain {
		scheme = "https"
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if mode == tlsx.Mutual {
			if c, err := tlsx.LoadClientTLSConfig(files.Cert, files.Key, files.CA); err == nil {
				cfg = c
			}
		}
		// #nosec G402 -- loopback probe of this same process; service
		// certificates name the service host, not localhost.
		cfg.InsecureSkipVerify = true
		tr.TLSClientConfig = cfg
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
	// #nosec G704 -- fixed loopback host and path; the port is validated above.
	resp, err := client.Get(scheme + "://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return 1
	}
	return 0
}

// Exit codes and output of -check-env (docs/configuration.md, "-check-env").
// Both are part of the v1 contract (docs/COMPATIBILITY.md, section 2.9).
const (
	// checkEnvOK: every check passed; stdout is exactly "check-env: ok".
	checkEnvOK = 0
	// checkEnvInvalid: the configuration has at least one problem; stderr
	// holds one "check-env: <problem>" line per problem and stdout is empty.
	checkEnvInvalid = 1
	// Exit code 2 is the flag package's: an unknown flag or a bad value on
	// the command line, before any check runs.
)

// reportCheckEnv writes the result of -check-env and returns the exit code.
// Every problem gets its own line with the same prefix, so a deployment
// script can count or grep them; error text never holds a secret value
// (config.Env names variables, not values).
func reportCheckEnv(stdout, stderr io.Writer, err error) int {
	if err == nil {
		_, _ = fmt.Fprintln(stdout, "check-env: ok")
		return checkEnvOK
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			_, _ = fmt.Fprintln(stderr, "check-env: "+line)
		}
	}
	return checkEnvInvalid
}

// Main is the whole main function of a service: it handles -check-env
// (run the same configuration, TLS-file and driver checks as start-up, connect
// to nothing, and exit), builds the service, runs setup to
// register routes/subscriptions, and runs until stopped.
func Main(name string, setup func(*Service) error, opts ...Option) {
	checkEnv := flag.Bool("check-env", false, "validate the environment and exit")
	healthcheck := flag.Bool("healthcheck", false, "probe this service's /healthz on localhost and exit 0 if healthy (container HEALTHCHECK)")
	flag.Parse()
	if *healthcheck {
		var o options
		for _, fn := range opts {
			fn(&o)
		}
		os.Exit(probe(o.public))
	}
	if *checkEnv {
		_, _, _, _, err := prepare(name, newOptions(opts))
		os.Exit(reportCheckEnv(os.Stdout, os.Stderr, err))
	}
	s, err := New(name, opts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(1)
	}
	if setup != nil {
		if err := setup(s); err != nil {
			s.Log.Error("setup failed", slog.String("error", err.Error()))
			_ = s.Shutdown(context.Background())
			os.Exit(1)
		}
	}
	if err := s.Run(); err != nil {
		os.Exit(1)
	}
}

// Package otlp exports a service's traces to an OpenTelemetry collector or
// any backend that speaks OTLP/HTTP (JSON encoding). Tracing is opt-in: the
// kit links no tracing library, and this driver is what adds spans for HTTP
// and service clients (through obs.UseTracing), W3C trace-context propagation,
// also through bus messages, and the exporter that sends them somewhere.
//
// Spans are sent in the background. While the collector is down they are lost
// and requests are not slowed; the service logs a warning at most once a
// minute.
//
//	service.Main("orders", setup, service.With(redis.New(), otlp.New()))
//
// Environment (the standard OpenTelemetry names):
//
//	OTEL_EXPORTER_OTLP_TRACES_ENDPOINT  full URL (https://collector:4318/v1/traces), or
//	OTEL_EXPORTER_OTLP_ENDPOINT         base URL; /v1/traces is appended
//	OTEL_EXPORTER_OTLP_HEADERS          "key=value,key=value" sent on every export (API keys)
//	OTEL_EXPORTER_OTLP_INSECURE         true allows a plain http endpoint outside dev
//	OTEL_SERVICE_NAME                   default: the service name
//	OTEL_TRACES_SAMPLER_ARG             share of new traces kept, 0..1 (default 1); a
//	                                    request's caller decides for traces it started
//
// Unconfigured and not Required, the driver stays idle and spans are not
// exported.
package otlp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/service"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Driver exports traces. Build it with New.
type Driver struct {
	required bool
	client   *http.Client
	url      string
	headers  map[string]string
	name     string
	env      string
	ratio    float64
	tp       *sdktrace.TracerProvider
}

// Option configures New.
type Option func(*Driver)

// Required makes an endpoint mandatory outside dev.
func Required() Option { return func(d *Driver) { d.required = true } }

// WithHTTPClient replaces the exporting client (custom TLS, proxies).
func WithHTTPClient(c *http.Client) Option { return func(d *Driver) { d.client = c } }

// New returns the OTLP trace driver. Building it installs the kit's tracing
// hooks (obs.UseTracing), so call it before service.Main builds handlers and
// clients, as in the package example.
func New(opts ...Option) *Driver {
	installTracing()
	d := &Driver{}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Name implements service.Driver.
func (d *Driver) Name() string { return "otlp" }

// Provides implements service.Provider: otlp provides none of the kit's
// capabilities (bus, kv, pubsub, ratelimit).
func (d *Driver) Provides() []string { return nil }

// Configure implements service.Driver.
func (d *Driver) Configure(env *config.Env, cfg service.Config) {
	d.url = env.String("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if d.url == "" {
		if base := env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""); base != "" {
			d.url = strings.TrimRight(base, "/") + "/v1/traces"
		}
	}
	d.name = env.String("OTEL_SERVICE_NAME", cfg.Name)
	d.env = cfg.AppEnv
	d.ratio = 1
	if v := env.String("OTEL_TRACES_SAMPLER_ARG", ""); v != "" {
		r, err := strconv.ParseFloat(v, 64)
		if err != nil || r < 0 || r > 1 {
			env.Check(errors.New("config: OTEL_TRACES_SAMPLER_ARG must be a number between 0 and 1"))
		}
		d.ratio = r
	}
	headers, err := parseHeaders(env.String("OTEL_EXPORTER_OTLP_HEADERS", ""))
	if err != nil {
		env.Check(err)
	}
	d.headers = headers
	switch {
	case d.url == "":
		if d.required && !cfg.Dev {
			env.Check(errors.New("config: OTEL_EXPORTER_OTLP_ENDPOINT (or _TRACES_ENDPOINT) is required outside dev"))
		}
	case strings.HasPrefix(d.url, "https://"):
	case strings.HasPrefix(d.url, "http://"):
		if !cfg.Dev && !env.Bool("OTEL_EXPORTER_OTLP_INSECURE", false) {
			env.Check(errors.New("config: the OTLP endpoint must be https outside dev (or set OTEL_EXPORTER_OTLP_INSECURE=true)"))
		}
	default:
		env.Check(errors.New("config: the OTLP endpoint must be an http(s) URL"))
	}
}

// Open implements service.Driver: it installs the global TracerProvider
// (OpenTelemetry's API is global) and flushes it at shutdown. OpenTelemetry's
// global error handler becomes one that logs to the service's logger.
func (d *Driver) Open(_ context.Context, s *service.Service) error {
	if d.url == "" {
		s.Log.Info("otlp: not configured (OTEL_EXPORTER_OTLP_ENDPOINT unset); traces are not exported")
		return nil
	}
	client := d.client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", d.name),
		attribute.String("deployment.environment.name", d.env),
	)
	d.tp = sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(NewExporter(d.url, d.headers, client)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(d.ratio))),
	)
	otel.SetErrorHandler(&warner{log: s.Log, now: time.Now})
	otel.SetTracerProvider(d.tp)
	s.OnShutdown(d.tp.Shutdown)
	s.Log.Info("otlp: exporting traces", slog.Float64("sample_ratio", d.ratio))
	return nil
}

// TracerProvider is the installed provider (nil when idle), for ForceFlush.
func (d *Driver) TracerProvider() *sdktrace.TracerProvider { return d.tp }

// parseHeaders reads "k=v,k=v". Values may be credentials: errors never
// contain them.
func parseHeaders(s string) (map[string]string, error) {
	out := map[string]string{}
	for i, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, errors.New("config: OTEL_EXPORTER_OTLP_HEADERS item " + strconv.Itoa(i+1) + " must look like key=value")
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

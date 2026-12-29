package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/resilience"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// apiPrefix is removed from every proxied path: /api/v1/auth/login reaches
// auth-service as /auth/login.
const apiPrefix = "/api/v1"

// Route maps a public path prefix to a backend.
type Route struct {
	Prefix string // "/api/v1/auth/"
	Target *url.URL
	Env    string // the variable the target was read from
}

// routeDefs are the four saas-core services behind the gateway, with the
// addresses saas-core's compose files use.
var routeDefs = []struct{ prefix, env, def string }{
	{"/api/v1/auth/", "AUTH_SERVICE_URL", "https://auth-service:3002"},
	{"/api/v1/users/", "USER_SERVICE_URL", "https://user-service:3003"},
	{"/api/v1/chat/", "CHAT_SERVICE_URL", "https://chat-service:3001"},
	{"/api/v1/notifications/", "NOTIFICATION_SERVICE_URL", "https://notification-service:3004"},
}

// loadRoutes reads the backend addresses. Outside dev every target must be
// https: the gateway reaches the services over mutual TLS only.
func loadRoutes(env *config.Env, dev bool) []Route {
	var out []Route
	for _, d := range routeDefs {
		raw := env.String(d.env, d.def)
		u, err := url.Parse(raw)
		switch {
		case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
			env.Check(fmt.Errorf("config: %s is not a valid http(s) URL", d.env))
			continue
		case u.Scheme != "https" && !dev:
			env.Check(fmt.Errorf("config: %s must use https outside dev (the gateway calls services over mutual TLS)", d.env))
			continue
		}
		out = append(out, Route{Prefix: d.prefix, Target: u, Env: d.env})
	}
	return out
}

// strippedHeaders are the removed shared-secret headers (ADR 0010). They are
// dropped from every client request so they can never be forged through the
// gateway, even toward a backend that is not on weft yet and still trusts them.
var strippedHeaders = [...]string{"X-Internal-Token", "X-Gateway-Secret"}

// Gateway is the public entry point of saas-core: routing, client address,
// CORS, rate limits and the app version gate.
type Gateway struct {
	log       *slog.Logger
	trusted   trustedProxies
	origins   originPolicy
	transport http.RoundTripper
	// legacySecret is sent to the backends as X-Gateway-Secret while any of
	// them is still the original saas-core service (migration shim, off by default).
	legacySecret string
	general, sse *ratelimit.RateLimiter
	// breakers are the per-route transports with retries and a circuit
	// breaker; /health/internal lists their state.
	breakers []*resilience.RoundTripper
}

// Per-route resilience, as the original gateway had it: two retries of GET and
// HEAD with a 5 second attempt timeout (time to the response headers), and a
// breaker per route.
const (
	routeRetries        = 2
	routeAttemptTimeout = 5 * time.Second
)

func newTransport(s *service.Service) http.RoundTripper {
	return obs.Transport(tlsx.Transport(internalTransport(), s.ClientTLS))
}

// internalTransport calls the services; newTransport adds mutual TLS.
func internalTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// The services are on the internal network: never through an HTTP(S)_PROXY
	// that happens to be set in the container's environment.
	t.Proxy = nil
	t.MaxIdleConnsPerHost = 64
	return t
}

// proxyBuffers is shared by the proxies of every route.
var proxyBuffers = httpx.NewBufferPool()

// routeHandler proxies one route: it strips the API prefix, removes the
// client's copy of the removed shared-secret headers and reports one client
// address.
func (g *Gateway) routeHandler(rt Route) http.Handler {
	// An upstream 5xx reaches the client with its own status, headers and body
	// (for example user-service's 503 photo_storage_unavailable); the breaker
	// still counts it, and a backend that cannot be reached, or whose breaker
	// is open, is a 502 from the ErrorHandler below.
	transport := resilience.NewRoundTripper(g.transport, rt.Prefix, routeRetries, routeAttemptTimeout,
		resilience.WithUpstream5xxPassthrough())
	g.breakers = append(g.breakers, transport)
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		BufferPool:    proxyBuffers,
		FlushInterval: -1, // stream SSE without buffering
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(rt.Target)
			pr.Out.Host = rt.Target.Host
			for _, h := range strippedHeaders {
				pr.Out.Header.Del(h)
			}
			// One client address in both headers apps read it from, so a client
			// cannot pass a forged one through X-Real-IP. (Rewrite has already
			// dropped Forwarded and the client's X-Forwarded-*.)
			client := g.trusted.clientIP(pr.In)
			pr.Out.Header.Set("X-Forwarded-For", client)
			pr.Out.Header.Set("X-Real-IP", client)
			pr.Out.Header.Set("X-Forwarded-Prefix", rt.Prefix)
			if id := httpx.RequestIDFrom(pr.In.Context()); id != "" {
				pr.Out.Header.Set(httpx.HeaderRequestID, id)
			}
			if g.legacySecret != "" {
				pr.Out.Header.Set("X-Gateway-Secret", g.legacySecret)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			g.log.Warn("upstream unavailable", slog.String("route", rt.Prefix), slog.String("error", err.Error()),
				slog.String("request_id", httpx.RequestIDFrom(r.Context())))
			httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "service unavailable", "target": rt.Prefix})
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Encoded slashes or dots could smuggle a path past prefix checks, and
		// so could backslashes (raw or %5C), which some servers behind a
		// gateway read as slashes.
		if strings.Contains(r.URL.RawPath, "%2") || strings.Contains(r.URL.Path, `\`) {
			httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		p := strings.TrimPrefix(r.URL.Path, apiPrefix)
		if p == "" || p[0] != '/' {
			p = "/" + p
		}
		out := r.Clone(r.Context())
		out.URL.Path, out.URL.RawPath = p, ""
		proxy.ServeHTTP(w, out)
	})
}

// Dependencies is the state of every route's circuit breaker.
func (g *Gateway) Dependencies() []resilience.BreakerStats {
	stats := make([]resilience.BreakerStats, 0, len(g.breakers))
	for _, b := range g.breakers {
		stats = append(stats, b.Stats())
	}
	return stats
}

// mount registers every route at its prefix and at the bare path without the
// trailing slash, so "DELETE /api/v1/notifications" is proxied instead of
// redirected.
func (g *Gateway) mount(s *service.Service, routes []Route) {
	for _, rt := range routes {
		h := g.routeHandler(rt)
		s.Handle(rt.Prefix, h)
		s.Handle(strings.TrimSuffix(rt.Prefix, "/"), h)
	}
}

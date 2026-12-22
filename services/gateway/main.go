// Command gateway is the single public entry point. It routes by path prefix
// to internal services, and on the way:
//   - removes the X-Internal-Token and X-Gateway-Secret headers a client sent
//     (weft no longer reads them, but a backend not yet on weft may)
//   - sets X-Forwarded-For and X-Real-IP to the real client address
//     (trusting a reported one only from TRUSTED_PROXIES)
//   - refuses /internal/ paths, which are for service-to-service calls only
//   - rate limits per client IP, shared by every instance (ratelimit.Store)
//   - answers CORS for CORS_ORIGINS
//   - streams responses (SSE) and passes WebSocket upgrades through
//
// Environment (in addition to the kit's):
//
//	ROUTES              "/auth/=http://auth:8080,/orders/=http://orders:8080"
//	API_PREFIX          optional prefix removed before routing (for example /api/v1)
//	TRUSTED_PROXIES     IPs of the TLS terminator in front (for example Caddy)
//	CORS_ORIGINS        exact browser origins allowed
//	RATE_LIMIT_PER_MIN  requests per client IP per minute (default 300)
package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"

	"github.com/omarmaarouf18/weft/drivers/redis"
)

func main() {
	// The gateway keeps no state of its own: Redis only shares the rate
	// limits between its instances.
	service.Main("gateway", setup, service.PublicListener(), service.WithoutBus(), service.WithLargeBodies("/"),
		service.With(redis.New(redis.Required(), redis.Provide(redis.CapLimits))))
}

// Route maps a path prefix to a backend.
type Route struct {
	Prefix string
	Target *url.URL
}

// ParseRoutes reads "prefix=url,prefix=url". Longer prefixes win.
func ParseRoutes(spec string) ([]Route, error) {
	var out []Route
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		prefix, target, ok := strings.Cut(item, "=")
		if !ok || !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") {
			return nil, fmt.Errorf("gateway: route %q must look like /prefix/=http://host:port", item)
		}
		if isInternal(prefix) {
			return nil, fmt.Errorf("gateway: route %q exposes internal paths", item)
		}
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("gateway: route %q has an invalid target", item)
		}
		out = append(out, Route{Prefix: prefix, Target: u})
	}
	if len(out) == 0 {
		return nil, errors.New("gateway: ROUTES is empty")
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].Prefix) > len(out[j].Prefix) })
	return out, nil
}

// strippedHeaders are the removed shared-secret headers (ADR 0010). The
// gateway drops them from every client request so they can never be
// forged through it.
var strippedHeaders = [...]string{"X-Internal-Token", "X-Gateway-Secret"}

func isInternal(path string) bool {
	p := strings.ToLower(path)
	return strings.HasPrefix(p, "/internal/") || strings.Contains(p, "/internal/") || p == "/internal"
}

func setup(s *service.Service) error {
	routes, err := ParseRoutes(s.Env.Required("ROUTES"))
	s.Env.Check(err)
	g := &Gateway{
		routes:    routes,
		prefix:    strings.TrimRight(s.Env.String("API_PREFIX", ""), "/"),
		trusted:   s.Env.List("TRUSTED_PROXIES"),
		origins:   s.Env.List("CORS_ORIGINS"),
		log:       s.Log,
		transport: newTransport(s),
	}
	perMin := s.Env.Int("RATE_LIMIT_PER_MIN", 300)
	if err := s.Env.Err(); err != nil {
		return err
	}
	if perMin > 0 {
		// Without a store (driver missing outside dev) the limiter denies
		// every request: fail closed.
		g.limiter = ratelimit.NewRateLimiter(s.Limits, perMin, time.Minute, "gateway:ip")
	}
	g.proxies = map[string]*httputil.ReverseProxy{}
	for _, r := range routes {
		g.proxies[r.Prefix] = g.newProxy(r)
	}
	s.Handle("/", g)
	s.Log.Info("gateway routes", slog.Any("routes", describe(routes)))
	return nil
}

func describe(rs []Route) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Prefix + " -> " + r.Target.Host
	}
	return out
}

func newTransport(s *service.Service) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = s.ClientTLS
	t.MaxIdleConnsPerHost = 64
	t.ResponseHeaderTimeout = 30 * time.Second
	return obs.Transport(t)
}

// Gateway is the routing handler.
type Gateway struct {
	routes    []Route
	proxies   map[string]*httputil.ReverseProxy
	prefix    string
	trusted   []string
	origins   []string
	limiter   *ratelimit.RateLimiter
	log       *slog.Logger
	transport http.RoundTripper
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.cors(w, r) {
		return
	}
	path := r.URL.Path
	if g.prefix != "" {
		if !strings.HasPrefix(path, g.prefix+"/") {
			httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		path = strings.TrimPrefix(path, g.prefix)
	}
	if isInternal(path) || strings.Contains(r.URL.RawPath, "%2") || strings.Contains(path, `\`) {
		// Encoded slashes or dots could smuggle a path past prefix checks,
		// and so could backslashes (raw or %5C), which some servers behind a
		// gateway read as slashes ("/orders/..\internal\x").
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	var route *Route
	for i := range g.routes {
		p := g.routes[i].Prefix
		// "/orders/" also matches "/orders" itself (POST /orders, GET /orders).
		if strings.HasPrefix(path, p) || path == strings.TrimSuffix(p, "/") {
			route = &g.routes[i]
			break
		}
	}
	if route == nil {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	client := g.clientIP(r)
	if g.limiter != nil {
		limited, retry, err := g.limiter.CheckAndRecordDetailed(client)
		if limited {
			if err != nil {
				g.log.Error("rate limiter unavailable", slog.String("error", err.Error()))
			}
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests", "code": "rate_limited"})
			return
		}
	}
	r.URL.Path = path
	r.URL.RawPath = ""
	r.Header.Set("X-Forwarded-For", client)
	g.proxies[route.Prefix].ServeHTTP(w, r)
}

func (g *Gateway) newProxy(rt Route) *httputil.ReverseProxy {
	target := rt.Target
	return &httputil.ReverseProxy{
		Transport:     g.transport,
		FlushInterval: -1, // stream SSE without buffering
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			// weft removed these shared headers (ADR 0010), but a backend
			// that is not on weft yet may still trust them: never pass on
			// a client's copy.
			for _, h := range strippedHeaders {
				pr.Out.Header.Del(h)
			}
			// One client address, in both headers apps read it from, so a
			// client cannot pass a forged one through X-Real-IP. (Rewrite has
			// already dropped Forwarded and the client's X-Forwarded-*.)
			client := pr.In.Header.Get("X-Forwarded-For")
			pr.Out.Header.Set("X-Forwarded-For", client)
			pr.Out.Header.Set("X-Real-IP", client)
			pr.Out.Header.Set("X-Forwarded-Prefix", g.prefix+rt.Prefix)
			if id := httpx.RequestIDFrom(pr.In.Context()); id != "" {
				pr.Out.Header.Set(httpx.HeaderRequestID, id)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			g.log.Warn("upstream unavailable", slog.String("route", rt.Prefix), slog.String("error", err.Error()),
				slog.String("request_id", httpx.RequestIDFrom(r.Context())))
			httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "service unavailable", "code": httpx.ErrCodeUnavailable})
		},
	}
}

// clientIP is the address the request came from, or, when that address is a
// trusted proxy, the first X-Forwarded-For entry it reported.
func (g *Gateway) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	for _, t := range g.trusted {
		if t == host {
			if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
				first, _, _ := strings.Cut(xff, ",")
				if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
					return ip.String()
				}
			}
			break
		}
	}
	return host
}

// cors answers preflight requests and sets headers for allowed origins. It
// returns true when the request was fully handled.
func (g *Gateway) cors(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	allowed := false
	for _, o := range g.origins {
		if strings.EqualFold(o, origin) {
			allowed = true
			break
		}
	}
	if !allowed {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Expose-Headers", "X-Request-ID, Retry-After")
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Request-ID")
		h.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

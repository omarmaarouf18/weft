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
//	TRUSTED_PROXIES     IPs or CIDR ranges of every proxy in front (the TLS
//	                    terminator, for example Caddy, and any CDN or load
//	                    balancer before it): "10.0.0.5,172.16.0.0/12"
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
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/tlsx"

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

// ParseTrustedProxies reads TRUSTED_PROXIES entries: single addresses
// ("10.0.0.5", "::1") or CIDR ranges ("10.0.0.0/8", "fd00::/8"). Anything else
// is an error, so a typo fails startup instead of silently trusting nobody.
func ParseTrustedProxies(items []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			p, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("gateway: TRUSTED_PROXIES entry %q is not an IP or CIDR range", item)
			}
			if p.Addr().Is4In6() {
				// ::ffff:10.0.0.0/104 means 10.0.0.0/8; clients are compared unmapped.
				if p.Bits() < 96 {
					return nil, fmt.Errorf("gateway: TRUSTED_PROXIES entry %q is not an IP or CIDR range", item)
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(item)
		if err != nil || a.Zone() != "" {
			return nil, fmt.Errorf("gateway: TRUSTED_PROXIES entry %q is not an IP or CIDR range", item)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

func isInternal(path string) bool {
	p := strings.ToLower(path)
	return strings.HasPrefix(p, "/internal/") || strings.Contains(p, "/internal/") || p == "/internal"
}

func setup(s *service.Service) error {
	routes, err := ParseRoutes(s.Env.Required("ROUTES"))
	s.Env.Check(err)
	trusted, err := ParseTrustedProxies(s.Env.List("TRUSTED_PROXIES"))
	s.Env.Check(err)
	g := &Gateway{
		routes:    routes,
		prefix:    strings.TrimRight(s.Env.String("API_PREFIX", ""), "/"),
		trusted:   trusted,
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
	g.buffers = httpx.NewBufferPool()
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
	t.MaxIdleConnsPerHost = 64
	t.ResponseHeaderTimeout = 30 * time.Second
	return obs.Transport(tlsx.Transport(t, s.ClientTLS))
}

// Gateway is the routing handler.
type Gateway struct {
	routes    []Route
	proxies   map[string]*httputil.ReverseProxy
	buffers   httputil.BufferPool
	prefix    string
	trusted   []netip.Prefix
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
		BufferPool:    g.buffers,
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
// trusted proxy, the client address the proxies reported in X-Forwarded-For.
//
// Every proxy appends the address it saw, so the header is believed from the
// right: trusted addresses are skipped and the first other one is the client.
// What stands left of it came from the client and is never read. When every
// entry is trusted the leftmost one is the client. An entry that is not an IP
// address, met before the client was found, means the peer address is used.
func (g *Gateway) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !g.isTrusted(host) {
		return host
	}
	client := host
	// A proxy may add its own header line instead of extending the last one.
	lines := r.Header.Values("X-Forwarded-For")
	for i := len(lines) - 1; i >= 0; i-- {
		rest, more := lines[i], true
		for more {
			cut := strings.LastIndexByte(rest, ',')
			entry := strings.TrimSpace(rest[cut+1:])
			if more = cut >= 0; more {
				rest = rest[:cut]
			}
			a, err := netip.ParseAddr(entry)
			// A zone is free text: it would let one address pass as many.
			if err != nil || a.Zone() != "" {
				return host
			}
			client = a.Unmap().String()
			if !g.isTrusted(client) {
				return client
			}
		}
	}
	return client
}

// isTrusted reports whether host (an IP address) falls in TRUSTED_PROXIES.
func (g *Gateway) isTrusted(host string) bool {
	if len(g.trusted) == 0 {
		return false
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	a = a.WithZone("").Unmap()
	for _, p := range g.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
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

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/version"
)

// originPolicy is the set of browser origins allowed by ALLOWED_ORIGIN.
type originPolicy struct {
	any   bool // "*": every origin (dev only)
	exact []string
}

// loadOrigins reads ALLOWED_ORIGIN. "*" would let any site call the API with
// the user's credentials, so only dev accepts it.
func loadOrigins(env *config.Env, dev bool) originPolicy {
	p := parseOrigins(env.List("ALLOWED_ORIGIN", "http://localhost:3000"))
	if p.any && !dev {
		env.Check(errors.New(`config: ALLOWED_ORIGIN "*" is only allowed in dev; list the origins`))
	}
	return p
}

func parseOrigins(list []string) originPolicy {
	var p originPolicy
	for _, o := range list {
		if o == "*" {
			p.any = true
			continue
		}
		p.exact = append(p.exact, o)
	}
	return p
}

func (p originPolicy) allows(origin string) bool {
	return p.any || slices.Contains(p.exact, origin)
}

// CORS answers preflight requests and sets Access-Control-Allow-Origin for
// allowed origins. As in the original gateway, every OPTIONS request is
// answered here with 200 (403 for an origin that is not allowed) and never
// reaches a backend or the rate limiter.
func (g *Gateway) CORS() httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			allowed := origin != "" && g.origins.allows(origin)
			h := w.Header()
			if allowed {
				if g.origins.any {
					h.Set("Access-Control-Allow-Origin", "*")
				} else {
					h.Set("Access-Control-Allow-Origin", origin)
					h.Add("Vary", "Origin")
				}
			}
			if r.Method == http.MethodOptions {
				if origin != "" && !allowed {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Reviewer-Token, X-App-Version, X-Request-ID")
				w.WriteHeader(http.StatusOK)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// largeBodyMarkers are the path fragments of the routes that take uploads.
var largeBodyMarkers = [...]string{"/upload", "/documents", "/attachment", "/photo"}

// BodyLimit holds request bodies to 1 MiB, and to the kit's 10 MiB on upload
// paths. The kit's limit is registered for "/" (the original decided by a
// path substring, which the kit's prefix rule cannot express), so this
// tightens it for every other path.
func BodyLimit() httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			large := false
			for _, m := range largeBodyMarkers {
				if strings.Contains(r.URL.Path, m) {
					large = true
					break
				}
			}
			if !large {
				r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ssePath is the notification stream: long-lived, and its clients reconnect
// aggressively after a network blip or a deploy, so it has a bucket of its own.
// Sharing the general one let reconnect storms lock a client out of every
// other endpoint (438 stream-driven 429s in six minutes, seen live).
const ssePath = "/api/v1/notifications/stream"

// RateLimit limits requests per client address: 300 a minute in general and
// 100 a minute on the stream. Loopback callers (probes) are exempt. Without a
// limiter store (outside dev) the limiter denies every request: fail closed.
func (g *Gateway) RateLimit() httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := g.trusted.clientIP(r)
			if isLoopback(ip) {
				next.ServeHTTP(w, r)
				return
			}
			rl := g.general
			if strings.HasPrefix(r.URL.Path, ssePath) {
				rl = g.sse
			}
			limited, wait, err := rl.CheckAndRecordDetailed(ip)
			if limited {
				if err != nil {
					g.log.Error("rate limiter unavailable", "error", err.Error())
				}
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
				httpx.WriteJSON(w, http.StatusTooManyRequests,
					map[string]string{"error": fmt.Sprintf("too many requests, locked out for %.0f seconds", wait.Seconds())})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// updateRequired is the body of a 426 answer.
type updateRequired struct {
	Error          string `json:"error"`
	Message        string `json:"message"`
	MinimumVersion string `json:"minimum_version"`
	LatestVersion  string `json:"latest_version"`
	CurrentVersion string `json:"current_version,omitempty"`
	DownloadURL    string `json:"download_url"`
}

func upgrade(w http.ResponseWriter, c version.PlatformVersions, message, current string) {
	httpx.WriteJSON(w, http.StatusUpgradeRequired, updateRequired{
		Error: "app_update_required", Message: message,
		MinimumVersion: c.MinimumSupportedVersion, LatestVersion: c.LatestVersion,
		CurrentVersion: current, DownloadURL: c.DownloadURL,
	})
}

// versionGateBypass reports the paths that are never gated: probes, the
// service info, and the gateway's own admin routes. The admin routes are
// called by the reviewer console and by operators, not by the mobile app;
// the original gated /admin/version, which locked the console out of the
// one switch that turns enforcement off.
func versionGateBypass(path string) bool {
	return path == "/health" || path == "/health/internal" || path == "/" ||
		strings.HasPrefix(path, "/api/v1/admin/version-config") || strings.HasPrefix(path, "/admin/")
}

// VersionGate refuses app versions below the minimum with 426 once
// enforcement is on. A request without X-App-Version passes during the
// rollout (enforcement off). When the policy cannot be read the request
// passes: an availability policy must not take the API down with MongoDB.
func VersionGate(store *version.Store) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if versionGateBypass(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			c, err := store.GetConfig(ctx)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			got := r.Header.Get("X-App-Version")
			if got == "" {
				if !c.EnforceMinimumVersion {
					next.ServeHTTP(w, r)
					return
				}
				upgrade(w, c, "X-App-Version header is required", "")
				return
			}
			clientVer, err := version.ParseSemVer(got)
			if err != nil {
				if c.EnforceMinimumVersion {
					upgrade(w, c, "Invalid X-App-Version header format", got)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			minVer, err := version.ParseSemVer(c.MinimumSupportedVersion)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			if clientVer.LessThan(minVer) && c.EnforceMinimumVersion {
				upgrade(w, c, "A required app update is available. Please update to continue using Waddify.", got)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/adminaudit"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/version"
)

// Admin serves the gateway's own routes: the app version policy and its audit
// records.
type Admin struct {
	versions *version.Store
	audit    *adminaudit.Store
	auth     *svcclient.Client // auth-service, to verify reviewer tokens
	events   *httpx.Auditor
	log      *slog.Logger
	trusted  trustedProxies
	// adminToken is the operator credential of /api/v1/admin/version-config
	// (X-Admin-Token). It is not the removed shared service secret: only
	// operators hold it.
	adminToken string
	// legacyInternal is sent to auth-service as X-Internal-Token on reviewer
	// verification while auth-service is still the original saas-core service
	// (migration shim, off by default).
	legacyInternal string
}

func secretEqual(got, want string) bool {
	// An unconfigured secret never authenticates.
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func methodNotAllowed(w http.ResponseWriter) {
	httpx.WriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

// Health is GET /health: the liveness answer saas-core's tooling uses.
func Health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// HealthInternal is GET /health/internal, for internal callers (certificate
// checked at the route): the state of the circuit breaker of every route.
func (g *Gateway) HealthInternal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "dependencies": g.Dependencies()})
}

// Info is GET /.
func Info(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"service": "api-gateway", "version": "0.1.0"})
}

func versionDetail(c version.PlatformVersions) string {
	return fmt.Sprintf("latest=%s min=%s enforce=%t revision=%d", c.LatestVersion, c.MinimumSupportedVersion, c.EnforceMinimumVersion, c.Revision)
}

// currentPolicy reads the stored policy, waiting at most 2 s for MongoDB.
func (a *Admin) currentPolicy(r *http.Request) (version.PlatformVersions, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	return a.versions.Current(ctx)
}

// writeUpdateError answers a failed UpdateConfig.
func writeUpdateError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, version.ErrPersist) {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "version store unavailable, config not saved", err)
		return
	}
	httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// VersionConfig is GET and PUT /api/v1/admin/version-config, guarded by the
// operator credential in X-Admin-Token.
func (a *Admin) VersionConfig(w http.ResponseWriter, r *http.Request) {
	if !secretEqual(r.Header.Get("X-Admin-Token"), a.adminToken) {
		httpx.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: invalid admin token"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		c, _ := a.currentPolicy(r) // MongoDB down: the last policy seen, which is the one enforced
		httpx.WriteJSON(w, http.StatusOK, c)
	case http.MethodPut:
		var req version.PlatformVersions
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		updated, err := a.versions.UpdateConfig(r.Context(), req)
		if err != nil {
			writeUpdateError(w, r, err)
			return
		}
		a.events.Emit(r.Context(), "VERSION_CONFIG_CHANGED", "admin", "", versionDetail(updated), a.trusted.clientIP(r))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"message": "version configuration updated successfully", "config": updated})
	default:
		methodNotAllowed(w)
	}
}

// reviewerUpdate is the body of PUT or POST /admin/version. Fields left out
// keep their current value.
type reviewerUpdate struct {
	LatestVersion           string `json:"latest_version"`
	MinimumSupportedVersion string `json:"minimum_supported_version"`
	EnforceMinimumVersion   *bool  `json:"enforce_minimum_version,omitempty"`
	DownloadURL             string `json:"download_url"`
	Reason                  string `json:"reason"`
}

// consoleClientIPHeader carries the reviewer's browser address. The console
// sets it; the gateway believes it only after the console's certificate has
// been verified, and only when it parses as an IP.
const consoleClientIPHeader = "X-Console-Client-IP"

func reviewerClientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get(consoleClientIPHeader)); ip != "" && net.ParseIP(ip) != nil {
		return ip
	}
	_, raw := peerAddr(r)
	return raw
}

// verifyReviewer asks auth-service whether token is a live reviewer session.
// It answers the request itself when it is not.
func (a *Admin) verifyReviewer(w http.ResponseWriter, r *http.Request, token, clientIP string) (id string, ok bool) {
	// auth-service on weft serves the gateway on a path outside /auth/, which
	// no client request reaches (the gateway also forwards public traffic with
	// the same certificate). The original auth-service has only
	// /auth/reviewer/verify and wants the shared token: that is what
	// LEGACY_INTERNAL_TOKEN means.
	path := "/internal/reviewer/verify"
	if a.legacyInternal != "" {
		path = "/auth/reviewer/verify"
	}
	req, err := a.auth.NewRequest(r.Context(), http.MethodGet, path, nil)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create reviewer auth request", err)
		return "", false
	}
	req.Header.Set("X-Reviewer-Token", token)
	// auth-service rate limits reviewers by this address. A client's
	// X-Forwarded-For is never forwarded (rotating it reset the limit).
	req.Header.Set(consoleClientIPHeader, clientIP)
	if a.legacyInternal != "" {
		req.Header.Set("X-Internal-Token", a.legacyInternal)
	}
	resp, err := a.auth.Send(req)
	if err != nil {
		// A 5xx from auth-service (svcclient reports it as an error after its
		// retries) is an outage the console should retry; the original gateway
		// answered 401 "invalid reviewer token" for it. An unreachable
		// auth-service stays 502, as before.
		status := http.StatusBadGateway
		if svcclient.StatusOf(err) >= 500 {
			status = http.StatusServiceUnavailable
		}
		httpx.WriteSafeError(w, r, status, httpx.ErrCodeUnavailable, "auth-service unavailable", err)
		return "", false
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusTooManyRequests:
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests"})
		return "", false
	case resp.StatusCode >= 500:
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "auth-service unavailable", nil)
		return "", false
	default:
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid reviewer token"})
		return "", false
	}
	var who struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&who); err != nil || who.ID == "" {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "invalid auth response", err)
		return "", false
	}
	return who.ID, true
}

func newAuditID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ReviewerVersion is GET, PUT and POST /admin/version for the reviewer
// console (certificate checked at the route, then the reviewer token).
func (a *Admin) ReviewerVersion(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.Header.Get("X-Reviewer-Token"))
	if token == "" {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing reviewer token"})
		return
	}
	clientIP := reviewerClientIP(r)
	reviewerID, ok := a.verifyReviewer(w, r, token, clientIP)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		c, _ := a.currentPolicy(r) // MongoDB down: the last policy seen, which is the one enforced
		httpx.WriteJSON(w, http.StatusOK, c)
	case http.MethodPut, http.MethodPost:
		a.reviewerUpdate(w, r, reviewerID, clientIP)
	default:
		methodNotAllowed(w)
	}
}

func (a *Admin) reviewerUpdate(w http.ResponseWriter, r *http.Request, reviewerID, clientIP string) {
	var req reviewerUpdate
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if len(reason) < 1 || len(reason) > 1000 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required (1-1000 characters)"})
		return
	}
	// The fields left out come from MongoDB, not from this instance's cache:
	// a cached policy could undo a change saved through another instance.
	next, err := a.currentPolicy(r)
	if err != nil {
		writeUpdateError(w, r, fmt.Errorf("%w: %w", version.ErrPersist, err))
		return
	}
	if req.LatestVersion != "" {
		next.LatestVersion = req.LatestVersion
	}
	if req.MinimumSupportedVersion != "" {
		next.MinimumSupportedVersion = req.MinimumSupportedVersion
	}
	if req.DownloadURL != "" {
		next.DownloadURL = req.DownloadURL
	}
	if req.EnforceMinimumVersion != nil {
		next.EnforceMinimumVersion = *req.EnforceMinimumVersion
	}
	if err := version.ValidateDownloadURL(next.DownloadURL); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	updated, err := a.versions.UpdateConfig(r.Context(), next)
	if err != nil {
		writeUpdateError(w, r, err)
		return
	}
	requestID := httpx.RequestIDFrom(r.Context())
	if requestID == "" {
		requestID = newAuditID()
	}
	rec := adminaudit.Record{
		ID: newAuditID(), Source: "api-gateway", ActorID: reviewerID, Action: adminaudit.ActionVersionUpdate,
		TargetType: "version_policy", TargetID: updated.ID, Reason: reason, Details: versionDetail(updated),
		RequestID: requestID, CreatedAt: time.Now().UTC(),
	}
	if err := a.audit.Append(r.Context(), rec); err != nil {
		a.log.Error("failed to persist admin audit record", slog.String("action", adminaudit.ActionVersionUpdate), slog.String("error", err.Error()))
		a.events.Emit(r.Context(), "ADMIN_AUDIT_WRITE_FAILED", reviewerID, "", "action="+adminaudit.ActionVersionUpdate, clientIP)
	}
	a.events.Emit(r.Context(), "ADMIN_VERSION_CONFIG_CHANGED", reviewerID, "",
		versionDetail(updated)+" reason="+reason, clientIP)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"message": "version configuration updated successfully", "config": updated})
}

var errBadFilter = map[string]string{"error": "invalid filter: from/to must be RFC 3339, limit 1-1000"}

// AuditList is GET /admin/internal/audit?actor_id=&action=&target_id=&from=&to=&limit=,
// read by auth-service for its merged admin audit view.
func (a *Admin) AuditList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use GET"})
		return
	}
	q := r.URL.Query()
	f := adminaudit.Filter{
		ActorID:  strings.TrimSpace(q.Get("actor_id")),
		Action:   strings.TrimSpace(q.Get("action")),
		TargetID: strings.TrimSpace(q.Get("target_id")),
	}
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				httpx.WriteJSON(w, http.StatusBadRequest, errBadFilter)
				return
			}
			t = t.UTC()
			*dst = &t
		}
	}
	limit := int64(100)
	if v := q.Get("limit"); v != "" {
		l, err := strconv.ParseInt(v, 10, 64)
		if err != nil || l < 1 || l > adminaudit.MaxLimit {
			httpx.WriteJSON(w, http.StatusBadRequest, errBadFilter)
			return
		}
		limit = l
	}
	records, total, err := a.audit.List(r.Context(), f, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query admin audit records", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"entries": records, "total": total})
}

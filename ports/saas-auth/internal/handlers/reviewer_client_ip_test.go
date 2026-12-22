package handlers

import (
	"net/http/httptest"
	"testing"
)

// TestGetReviewerClientIP_TrustsOnlyConsoleHeaderFromAService pins the
// ADMIN-API-FIX rule for the reviewer rate-limit key: X-Forwarded-For and
// X-Real-IP are never trusted (any hop can append to them, so rotating them
// reset the per-IP limit); the dedicated X-Console-Client-IP header is
// trusted only on a request from a service of the internal network,
// identified by its verified certificate, and only when it parses as an IP.
// Everything else keys on RemoteAddr.
func TestGetReviewerClientIP_TrustsOnlyConsoleHeaderFromAService(t *testing.T) {
	a := &Auth{reviewerCallers: []string{CallerConsole}, internalCallers: []string{CallerChat}, gatewayIdentity: "api-gateway"}

	cases := []struct {
		name    string
		peer    string
		headers map[string]string
		want    string
	}{
		{"rotating XFF from the console keys on RemoteAddr", CallerConsole,
			map[string]string{"X-Forwarded-For": "198.51.100.7"}, "172.20.0.9"},
		{"X-Real-IP from the console keys on RemoteAddr", CallerConsole,
			map[string]string{"X-Real-IP": "198.51.100.8"}, "172.20.0.9"},
		{"XFF from the gateway keys on RemoteAddr", "api-gateway",
			map[string]string{"X-Forwarded-For": "198.51.100.9"}, "172.20.0.9"},
		{"console header from the console is trusted", CallerConsole,
			map[string]string{"X-Console-Client-IP": "203.0.113.10", "X-Forwarded-For": "198.51.100.7"}, "203.0.113.10"},
		{"console header from the gateway is trusted", "api-gateway",
			map[string]string{"X-Console-Client-IP": "203.0.113.11"}, "203.0.113.11"},
		{"console header from another internal service is trusted", CallerChat,
			map[string]string{"X-Console-Client-IP": "203.0.113.12"}, "203.0.113.12"},
		{"console header without a certificate is ignored", "",
			map[string]string{"X-Console-Client-IP": "203.0.113.10"}, "172.20.0.9"},
		{"console header from an unknown service is ignored", "stranger",
			map[string]string{"X-Console-Client-IP": "203.0.113.10"}, "172.20.0.9"},
		{"console header that is not an IP is ignored", CallerConsole,
			map[string]string{"X-Console-Client-IP": "tok_prefix:abc"}, "172.20.0.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/auth/reviewer/verify", nil)
			req.RemoteAddr = "172.20.0.9:50000"
			if tc.peer != "" {
				setPeerName(req, tc.peer)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := a.getReviewerClientIP(req); got != tc.want {
				t.Fatalf("getReviewerClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

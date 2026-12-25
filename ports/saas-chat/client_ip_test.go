package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
)

// auth-service locks a client out after three refused reviewer tokens. It has
// to know which client sent them: without the address every reviewer in the
// chat shares one budget, and a stranger's made-up tokens lock them all out.
func TestReviewerCheckNamesTheClient(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		name, method, path, caller string
		forwarded, console         string
		want                       string
	}{
		{name: "socket", method: "GET", path: "/chat/ws", caller: "api-gateway", forwarded: "203.0.113.7, 172.20.0.4", want: "203.0.113.7"},
		{name: "history", method: "GET", path: "/chat/history?channel=job:1", caller: "api-gateway", forwarded: "203.0.113.7", want: "203.0.113.7"},
		{name: "upload", method: "POST", path: "/chat/tickets/t1/attachment", caller: "api-gateway", forwarded: "203.0.113.7", want: "203.0.113.7"},
		{name: "a client cannot name another", method: "GET", path: "/chat/history?channel=job:1", caller: "api-gateway", forwarded: "203.0.113.7", console: "198.51.100.1", want: "203.0.113.7"},
		{name: "console admin route", method: "GET", path: "/chat/admin/tickets", caller: "reviewer-console", console: "198.51.100.1", want: "198.51.100.1"},
		{name: "console public route", method: "GET", path: "/chat/history?channel=job:1", caller: "reviewer-console", console: "198.51.100.1", want: "198.51.100.1"},
		{name: "not an address", method: "GET", path: "/chat/history?channel=job:1", caller: "api-gateway", forwarded: "unknown", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := e.f.reviewerCalls.Load()
			r := httptest.NewRequest(tt.method, tt.path, nil)
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{tt.caller}}}}}
			r.Header.Set("X-Reviewer-Token", "made-up")
			if tt.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tt.forwarded)
			}
			if tt.console != "" {
				r.Header.Set("X-Console-Client-IP", tt.console)
			}
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want the token refused", w.Code)
			}
			if got := e.f.reviewerCalls.Load() - before; got != 1 {
				t.Fatalf("%d reviewer checks, want 1", got)
			}
			if got := e.f.reviewerIP.Load(); got != tt.want {
				t.Errorf("client address sent = %q, want %q", got, tt.want)
			}
		})
	}
}

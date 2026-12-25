package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

// Failed reviewer checks that the chat service relays lock only the client
// that caused them: not a reviewer on another address, not the console, and
// not everyone through the global ceiling.
func TestRelayedReviewerFailuresStayWithTheirClient(t *testing.T) {
	ev := newEnv(t, func(c *Config) {
		// Chat is named by the endpoint alone here, not by the configuration.
		c.InternalCallers = []string{CallerUser}
		c.ReviewerCallers = []string{CallerConsole}
	})
	a := ev.A
	const token = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	if err := ev.Store.AddReviewer(context.Background(), &models.Reviewer{ID: "rev-relayed", Name: "Relayed", Token: token}); err != nil {
		t.Fatalf("add reviewer: %v", err)
	}

	verify := func(peer, clientIP, token string) int {
		req := httptest.NewRequest(http.MethodGet, "/auth/reviewer/verify", nil)
		req.RemoteAddr = "172.20.0.9:50000"
		req.TLS = peerTLS(peer)
		if clientIP != "" {
			req.Header.Set(ConsoleClientIPHeader, clientIP)
		}
		req.Header.Set("X-Reviewer-Token", token)
		rec := httptest.NewRecorder()
		a.VerifyReviewer(rec, req)
		return rec.Code
	}

	// Ten addresses, three made-up tokens each: past the global ceiling of 20.
	for i := range 30 {
		verify(CallerChat, fmt.Sprintf("203.0.113.%d", i/3+1), fmt.Sprintf("made-up-%d", i))
	}
	if got := verify(CallerChat, "203.0.113.1", token); got != http.StatusTooManyRequests {
		t.Errorf("the client that failed three times = %d, want 429", got)
	}
	if got := verify(CallerChat, "198.51.100.1", token); got != http.StatusOK {
		t.Errorf("a reviewer on another address, through chat = %d, want 200", got)
	}
	for _, peer := range []string{CallerConsole, CallerUser, CallerNotification} {
		if got := verify(peer, "203.0.113.1", token); got != http.StatusOK {
			t.Errorf("a reviewer through %s, same address as a locked chat client = %d, want 200", peer, got)
		}
	}

	// A chat service that does not send the client's address keeps working,
	// and its shared key still limits guessing.
	if got := verify(CallerChat, "", token); got != http.StatusOK {
		t.Errorf("chat without the client address = %d, want 200", got)
	}
	for i := range 3 {
		verify(CallerChat, "", fmt.Sprintf("made-up-no-ip-%d", i))
	}
	if got := verify(CallerChat, "", token); got != http.StatusTooManyRequests {
		t.Errorf("chat without the client address, after three failures = %d, want 429", got)
	}

	// Failures of the console still count toward the global ceiling.
	for i := range 21 {
		verify(CallerConsole, fmt.Sprintf("192.0.2.%d", i+1), fmt.Sprintf("made-up-console-%d", i))
	}
	if got := verify(CallerConsole, "192.0.2.200", token); got != http.StatusTooManyRequests {
		t.Errorf("the console past the global ceiling = %d, want 429", got)
	}
}

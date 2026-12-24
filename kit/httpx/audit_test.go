package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAuditLineCarriesEveryField: the log line is the audit trail of record
// (it is written even without a sink), so each field must be in it.
func TestAuditLineCarriesEveryField(t *testing.T) {
	var out bytes.Buffer
	a := NewAuditor("auth", WithAuditOutput(&out))
	a.Emit(context.Background(), "login_success", "u1", "t1", "email", "203.0.113.7")

	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("not one JSON line: %q", out.String())
	}
	want := map[string]string{
		"msg": "security_event", "event_type": "login_success", "service": "auth",
		"actor_id": "u1", "tenant_id": "t1", "detail": "email", "client_ip": "203.0.113.7",
	}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s = %v, want %q", k, line[k], v)
		}
	}
	if _, err := time.Parse(time.RFC3339, line["timestamp"].(string)); err != nil {
		t.Errorf("timestamp %v is not RFC 3339", line["timestamp"])
	}
}

// TestAuditShipsToTheSinkAndDrainsOnClose: every event reaches the sink,
// and Close waits for the queue to drain.
func TestAuditShipsToTheSinkAndDrainsOnClose(t *testing.T) {
	var mu sync.Mutex
	var got []SecurityEvent
	sink := SinkFunc(func(_ context.Context, ev SecurityEvent) error {
		time.Sleep(time.Millisecond) // slower than Emit, so the queue fills
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		return nil
	})
	a := NewAuditor("auth", WithSink(sink), WithAuditOutput(&bytes.Buffer{}))
	for i := 0; i < 20; i++ {
		a.Emit(context.Background(), "otp_verify_failed", "", "", "email", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.Close(ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 20 || a.Dropped() != 0 {
		t.Fatalf("shipped %d, dropped %d; want 20 and 0", len(got), a.Dropped())
	}
	if got[0].EventType != "otp_verify_failed" || got[0].Service != "auth" || got[0].Detail != "email" {
		t.Fatalf("shipped event = %+v", got[0])
	}
}

// TestAuditNeverBlocksTheRequest: a stuck sink fills the queue; Emit keeps
// returning at once, still writes the log line, and counts what it dropped.
func TestAuditNeverBlocksTheRequest(t *testing.T) {
	release := make(chan struct{})
	sink := SinkFunc(func(context.Context, SecurityEvent) error { <-release; return nil })
	var out bytes.Buffer
	a := NewAuditor("auth", WithSink(sink), WithQueueCapacity(2), WithAuditOutput(&out))

	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			a.Emit(context.Background(), "user_revoked", "u1", "", "", "")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Emit blocked on a stuck sink")
	}
	// One event may be with the worker, two in the queue: at least 7 dropped.
	if d := a.Dropped(); d < 7 {
		t.Fatalf("dropped = %d, want at least 7", d)
	}
	if n := strings.Count(out.String(), `"event_type":"user_revoked"`); n != 10 {
		t.Fatalf("%d log lines, want 10: the log line is written even when shipping drops", n)
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	a.Close(ctx)
}

// TestAuditAfterClose: a request still running when shutdown stopped
// waiting may emit after Close. That is logged and counted, never a panic;
// closing twice is harmless, and so is a nil Auditor.
func TestAuditAfterClose(t *testing.T) {
	var out bytes.Buffer
	a := NewAuditor("auth", WithSink(SinkFunc(func(context.Context, SecurityEvent) error { return nil })), WithAuditOutput(&out))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	a.Emit(ctx, "login_success", "u1", "", "", "")
	a.Close(ctx)
	a.Close(ctx)
	a.Emit(ctx, "logout", "u1", "", "", "")
	if a.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1 (the event after Close)", a.Dropped())
	}
	if !strings.Contains(out.String(), `"event_type":"logout"`) {
		t.Fatal("the event after Close was not logged")
	}

	var none *Auditor
	none.Emit(ctx, "login_success", "", "", "", "")
	none.Close(ctx)
}

// TestAuditWithoutSinkHasNoQueue: an Auditor that only logs (every service
// that sets no Sink) must not hold the shipping queue, about 110 KB of heap
// at the default capacity.
func TestAuditWithoutSinkHasNoQueue(t *testing.T) {
	var out bytes.Buffer
	a := NewAuditor("auth", WithAuditOutput(&out))
	a.Emit(context.Background(), "login_success", "u1", "t1", "", "")
	a.Close(context.Background())
	if a.queue != nil {
		t.Fatalf("queue allocated without a sink (cap %d)", cap(a.queue))
	}
	b := NewAuditor("auth", WithAuditOutput(&out), WithQueueCapacity(7),
		WithSink(SinkFunc(func(context.Context, SecurityEvent) error { return nil })))
	b.Emit(context.Background(), "login_success", "u1", "t1", "", "")
	if cap(b.queue) != 7 {
		t.Fatalf("queue capacity = %d, want 7", cap(b.queue))
	}
	b.Close(context.Background())
}

// The audit trail is kept for long and shipped off the host: a token passed
// as the actor or in the detail must reach neither the line nor the sink.
func TestAuditRedactsTokens(t *testing.T) {
	const jwt = "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1MSJ9.c2lnbmF0dXJlLXNpZ25hdHVyZQ"
	var out bytes.Buffer
	var shipped SecurityEvent
	a := NewAuditor("auth", WithAuditOutput(&out), WithSink(SinkFunc(func(_ context.Context, ev SecurityEvent) error {
		shipped = ev
		return nil
	})))
	a.Emit(context.Background(), "refused", jwt, "tenant-1", "Bearer "+jwt, "203.0.113.7")
	a.Close(context.Background())
	if strings.Contains(out.String(), "c2lnbmF0") || !strings.Contains(out.String(), "tenant-1") {
		t.Fatalf("line = %s", out.String())
	}
	if shipped.ActorID != "[REDACTED]" || shipped.Detail != "Bearer [REDACTED]" || shipped.ClientIP != "203.0.113.7" {
		t.Fatalf("shipped %+v", shipped)
	}
}

package httpx

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omarmaarouf18/weft/kit/redact"
)

// SecurityEvent is one security-relevant event (login failure, lockout,
// revoked token use, privilege change, ...). It is always written as a
// structured JSON log line and, when a Sink is configured, shipped to it.
type SecurityEvent struct {
	Timestamp string `json:"timestamp"`
	EventType string `json:"event_type"`
	Service   string `json:"service"`
	ActorID   string `json:"actor_id,omitempty"`
	TenantID  string `json:"tenant_id,omitempty"`
	Detail    string `json:"detail,omitempty"`
	ClientIP  string `json:"client_ip,omitempty"`
}

// Sink receives security events for off-host storage (CloudWatch, Loki, a
// SIEM, an event bus topic, ...). Ship runs on the auditor's single worker
// goroutine, never on the request path, and should bound its own latency.
type Sink interface {
	Ship(ctx context.Context, ev SecurityEvent) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(ctx context.Context, ev SecurityEvent) error

// Ship implements Sink.
func (f SinkFunc) Ship(ctx context.Context, ev SecurityEvent) error { return f(ctx, ev) }

// Auditor emits security events. The stdout line is synchronous and always
// happens; shipping to the Sink is asynchronous through a bounded queue, and
// events that do not fit are dropped and counted instead of blocking the
// caller.
type Auditor struct {
	service string
	logger  *slog.Logger
	sink    Sink
	queue   chan SecurityEvent // made by startWorker: only an Auditor with a Sink pays for it
	qcap    int
	dropped atomic.Int64
	once    sync.Once
	done    chan struct{}
	// mu guards closed: Emit holds it for reading while it queues, Close
	// for writing while it closes the queue, so an event emitted after
	// Close (a request still running when shutdown gave up waiting) is
	// dropped and counted instead of sending on a closed channel.
	mu     sync.RWMutex
	closed bool
}

// AuditorOption configures an Auditor.
type AuditorOption func(*Auditor)

// WithSink ships every event to s in addition to the log line.
func WithSink(s Sink) AuditorOption { return func(a *Auditor) { a.sink = s } }

// WithAuditOutput writes the JSON log lines to w instead of stdout.
func WithAuditOutput(w io.Writer) AuditorOption {
	return func(a *Auditor) { a.logger = slog.New(slog.NewJSONHandler(w, nil)) }
}

// WithQueueCapacity sets the shipping backlog bound (default 1000).
func WithQueueCapacity(n int) AuditorOption {
	return func(a *Auditor) {
		if n > 0 {
			a.qcap = n
		}
	}
}

// NewAuditor builds an Auditor for service.
func NewAuditor(service string, opts ...AuditorOption) *Auditor {
	a := &Auditor{
		service: service,
		logger:  slog.New(slog.NewJSONHandler(os.Stdout, nil)),
		qcap:    1000,
		done:    make(chan struct{}),
	}
	for _, o := range opts {
		if o != nil {
			o(a)
		}
	}
	return a
}

// Emit records one security event. A signed token or a "Bearer ..." credential
// passed by mistake (as the actor, or in the detail) is replaced by
// "[REDACTED]" in the log line and in what the Sink gets.
func (a *Auditor) Emit(ctx context.Context, eventType, actorID, tenantID, detail, clientIP string) {
	if a == nil {
		return
	}
	ev := SecurityEvent{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		EventType: eventType,
		Service:   a.service,
		ActorID:   redact.Tokens(actorID),
		TenantID:  redact.Tokens(tenantID),
		Detail:    redact.Tokens(detail),
		ClientIP:  clientIP,
	}
	a.logger.LogAttrs(ctx, slog.LevelInfo, "security_event",
		slog.String("timestamp", ev.Timestamp),
		slog.String("event_type", ev.EventType),
		slog.String("service", ev.Service),
		slog.String("actor_id", ev.ActorID),
		slog.String("tenant_id", ev.TenantID),
		slog.String("detail", ev.Detail),
		slog.String("client_ip", ev.ClientIP),
	)
	if a.sink == nil {
		return
	}
	a.once.Do(a.startWorker)
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		a.dropped.Add(1)
		return
	}
	select {
	case a.queue <- ev:
	default:
		n := a.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			a.logger.Warn("security event queue full, events dropped", slog.Int64("dropped_total", n))
		}
	}
}

// Dropped reports how many events were not shipped: the queue was full, or
// the Auditor was already closed. The log line is written either way.
func (a *Auditor) Dropped() int64 { return a.dropped.Load() }

// Close stops the shipping worker after it drains the queue, waiting at most
// until ctx is done. Calling it again only waits again; events emitted after
// it are logged but not shipped.
func (a *Auditor) Close(ctx context.Context) {
	if a == nil || a.sink == nil {
		return
	}
	a.once.Do(a.startWorker)
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		close(a.queue)
	}
	a.mu.Unlock()
	select {
	case <-a.done:
	case <-ctx.Done():
	}
}

func (a *Auditor) startWorker() {
	// Made here, not in NewAuditor: every service has an Auditor but few
	// have a Sink, and 1000 queued events are about 110 KB of heap.
	a.queue = make(chan SecurityEvent, a.qcap)
	go func() {
		defer close(a.done)
		for ev := range a.queue {
			// The shipping deadline is independent of any request so that
			// a cancelled request cannot suppress its own audit trail.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := a.sink.Ship(ctx, ev); err != nil {
				a.logger.Error("security event shipping failed", slog.String("event_type", ev.EventType), slog.String("error", err.Error()))
			}
			cancel()
		}
	}()
}

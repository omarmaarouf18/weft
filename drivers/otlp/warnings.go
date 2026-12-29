package otlp

import (
	"log/slog"
	"sync"
	"time"
)

// warnEvery is how often failures to export are logged.
const warnEvery = time.Minute

// warner is the OpenTelemetry error handler of a service. The SDK reports
// every batch it could not deliver, many times a second on a busy service
// whose collector is down, and prints it to stderr by default. warner logs
// the first failure and then at most one line per warnEvery, with the number
// of failures it left out.
type warner struct {
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex
	next    time.Time // no line before this
	skipped int
}

// Handle implements otel.ErrorHandler.
func (w *warner) Handle(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	now := w.now()
	if now.Before(w.next) {
		w.skipped++
		w.mu.Unlock()
		return
	}
	skipped := w.skipped
	w.skipped, w.next = 0, now.Add(warnEvery)
	w.mu.Unlock()
	w.log.Warn("otlp: exporting traces failed, spans are lost; requests are not affected",
		slog.String("error", err.Error()), slog.Int("failures_not_logged", skipped))
}

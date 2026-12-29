package otlp

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestWarnerIsBounded(t *testing.T) {
	var out bytes.Buffer
	now := time.Unix(1_700_000_000, 0)
	w := &warner{log: slog.New(slog.NewTextHandler(&out, nil)), now: func() time.Time { return now }}
	lines := func() int { return strings.Count(out.String(), "\n") }

	w.Handle(nil)
	if lines() != 0 {
		t.Fatalf("logged a nil error: %s", out.String())
	}
	for range 100 {
		w.Handle(errors.New("connection refused"))
	}
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "connection refused") {
		t.Fatalf("100 failures at once must log one warning:\n%s", out.String())
	}
	now = now.Add(warnEvery)
	w.Handle(errors.New("connection refused"))
	if lines() != 2 || !strings.Contains(out.String(), "failures_not_logged=99") {
		t.Fatalf("a minute later there must be a second line that counts the others:\n%s", out.String())
	}
}

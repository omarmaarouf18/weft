package logsafe

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestPrintfCleansEveryKindOfArgument(t *testing.T) {
	buf := capture(t)
	Printf("user %s err %v id %d", "a@b.c\r\nINJECTED", errors.New("boom\nFORGED"), 7)
	out := buf.String()
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("log output has more than one line: %q", out)
	}
	if !strings.Contains(out, "a@b.cINJECTED") || !strings.Contains(out, "boomFORGED") || !strings.Contains(out, "id 7") {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestPrintfLevel(t *testing.T) {
	buf := capture(t)
	Printf("[AUTH ERROR] failed")
	Printf("[AUTH] fine")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[1], "level=INFO") {
		t.Fatalf("levels: %q", lines)
	}
}

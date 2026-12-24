package logx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

const secret = "s3cr3t-value-that-must-not-appear"

// TestSecretAttributesAreRedacted: every attribute whose key names a
// secret is replaced, in any case, at the top level and inside groups, and
// in both output formats; the rest is logged as is.
func TestSecretAttributesAreRedacted(t *testing.T) {
	keys := []string{"password", "client_secret", "refresh_token", "Authorization", "cookie",
		"otp", "api_key", "APIKey", "private_key", "X-Api-Key-Token"}
	for _, dev := range []bool{false, true} {
		var out bytes.Buffer
		l := New(Options{Service: "auth", Dev: dev, Output: &out})
		var args []any
		for _, k := range keys {
			args = append(args, slog.String(k, secret))
		}
		args = append(args, slog.Group("req", slog.String("token", secret), slog.String("path", "/auth/me")))
		args = append(args, slog.String("user_id", "u1"))
		l.Info("event", args...)

		s := out.String()
		if strings.Contains(s, secret) {
			t.Fatalf("dev=%v: a secret value was logged: %s", dev, s)
		}
		if n := strings.Count(s, "[REDACTED]"); n != len(keys)+1 {
			t.Errorf("dev=%v: %d values redacted, want %d: %s", dev, n, len(keys)+1, s)
		}
		for _, keep := range []string{"/auth/me", "u1", "auth"} {
			if !strings.Contains(s, keep) {
				t.Errorf("dev=%v: %q is missing, only secrets are redacted: %s", dev, keep, s)
			}
		}
	}
}

// TestCredentialsInURIsAreRedacted: an attribute named like a URI, URL or
// DSN keeps its address but loses its credentials.
func TestCredentialsInURIsAreRedacted(t *testing.T) {
	var out bytes.Buffer
	l := New(Options{Output: &out})
	l.Info("connect",
		slog.String("mongo_uri", "mongodb://app:"+secret+"@db:27017/app"),
		slog.String("REDIS_URL", "redis://:"+secret+"@cache:6379/0"),
		slog.String("dsn", "postgres://app:"+secret+"@pg/app?sslmode=require"))
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), secret) {
		t.Fatalf("a credential was logged: %s", out.String())
	}
	for k, host := range map[string]string{"mongo_uri": "db:27017", "REDIS_URL": "cache:6379", "dsn": "pg"} {
		if v, _ := line[k].(string); !strings.Contains(v, host) {
			t.Errorf("%s = %q, want the address %s kept", k, v, host)
		}
	}
}

// TestProductionLogsAreJSONWithTheService: production output is one JSON
// object per line tagged with the service; the level filter applies.
func TestProductionLogsAreJSONWithTheService(t *testing.T) {
	var out bytes.Buffer
	l := New(Options{Service: "gateway", Level: "warn", Output: &out})
	l.Info("hidden")
	l.Warn("shown")
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &line); err != nil {
		t.Fatalf("want exactly one JSON line, got %q", out.String())
	}
	if line["msg"] != "shown" || line["service"] != "gateway" {
		t.Fatalf("line = %v", line)
	}
}

// TestTokensAreRedactedAnywhere: a token whose attribute is not named like a
// secret is still caught, in the message, in a string and in an error.
func TestTokensAreRedactedAnywhere(t *testing.T) {
	const jwt = "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1MSJ9.c2lnbmF0dXJlLXNpZ25hdHVyZQ"
	for _, dev := range []bool{false, true} {
		var out bytes.Buffer
		l := New(Options{Dev: dev, Output: &out})
		l.Info("refused "+jwt, slog.String("actor", jwt), slog.Any("error", errors.New("verify "+jwt+": expired")),
			slog.String("header", "Bearer opaque-credential-0123456789"), slog.String("callback_url", "https://x.test/cb/"+jwt),
			slog.Group("req", slog.String("path", "/ws/"+jwt)), slog.String("user_id", "u1"), slog.Any("cause", errors.New("plain")))
		s := out.String()
		if strings.Contains(s, "c2lnbmF0") || strings.Contains(s, "opaque-credential") {
			t.Fatalf("dev=%v: a token was logged: %s", dev, s)
		}
		for _, keep := range []string{"refused [REDACTED]", "expired", "Bearer [REDACTED]", "/ws/[REDACTED]", "u1", "plain"} {
			if !strings.Contains(s, keep) {
				t.Errorf("dev=%v: %q is missing: %s", dev, keep, s)
			}
		}
	}
}

type ptrError struct{ msg string }

func (e *ptrError) Error() string { return e.msg }

// TestLoggingANilErrorPointerDoesNotPanic: slog prints it, so must New's logger.
func TestLoggingANilErrorPointerDoesNotPanic(t *testing.T) {
	var out bytes.Buffer
	var e *ptrError
	New(Options{Output: &out}).Info("x", slog.Any("error", e))
	if !strings.Contains(out.String(), `"msg":"x"`) {
		t.Fatalf("line = %s", out.String())
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectsAllErrors(t *testing.T) {
	e := FromMap(map[string]string{"APP_ENV": "production", "N": "x", "D": "soon", "S": "short"})
	e.Required("MISSING")
	e.Int("N", 1)
	e.Duration("D", time.Second)
	e.Secret("S")
	err := e.Err()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"MISSING", "N must be an integer", "D must be a duration", "S must be at least"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "short") {
		t.Error("secret value leaked")
	}
}

func TestDevAndDefaults(t *testing.T) {
	e := FromMap(map[string]string{"APP_ENV": "LOCAL", "L": " a, ,b ", "B": "true"})
	if !e.Dev() {
		t.Fatal("APP_ENV=LOCAL is dev")
	}
	if e.Secret("WEAK_OK") != "" || e.Err() == nil {
		t.Fatal("Secret still requires a value in dev")
	}
	e = FromMap(map[string]string{"APP_ENV": "local", "S": "short", "L": "a, ,b", "B": "true"})
	e.Secret("S")
	if e.Err() != nil {
		t.Fatalf("weak secret allowed in dev: %v", e.Err())
	}
	if got := e.List("L"); len(got) != 2 || got[1] != "b" {
		t.Fatalf("list = %v", got)
	}
	if !e.Bool("B", false) || e.String("NONE", "def") != "def" {
		t.Fatal("defaults")
	}
	if FromMap(nil).Dev() || FromMap(map[string]string{"APP_ENV": "prod-typo"}).Dev() {
		t.Fatal("unset or unknown APP_ENV must be production")
	}
}

func TestValuesFromFiles(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "jwt")
	if err := os.WriteFile(secretFile, []byte("0123456789abcdef0123456789abcdef-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := FromMap(map[string]string{"APP_ENV": "production", "TEST_SECRET_FILE": secretFile, "PORT_FILE": secretFile})
	if got := e.Secret("TEST_SECRET"); got != "0123456789abcdef0123456789abcdef-from-file" {
		t.Fatalf("Secret = %q (trailing newline must be dropped)", got)
	}
	if err := e.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	both := FromMap(map[string]string{"APP_ENV": "test", "X": "env", "X_FILE": secretFile})
	if v := both.String("X", "def"); v != "def" {
		t.Fatalf("String with both set = %q, want the default", v)
	}
	if err := both.Err(); err == nil || !strings.Contains(err.Error(), "set X or X_FILE, not both") {
		t.Fatalf("err = %v", err)
	}

	missing := FromMap(map[string]string{"APP_ENV": "test", "Y_FILE": filepath.Join(dir, "absent")})
	missing.String("Y", "")
	missing.String("Y", "") // read once: one error, not two
	err := missing.Err()
	if err == nil || strings.Count(err.Error(), "Y_FILE") != 1 {
		t.Fatalf("err = %v, want one Y_FILE error", err)
	}
}

func TestBlobSkipsStrengthRule(t *testing.T) {
	// A short, placeholder-looking value fails Secret in production; a
	// blob is structured data, so the same value passes Blob.
	const key = `{"type":"service_account","private_key":"changeme"}`
	e := FromMap(map[string]string{"APP_ENV": "production", "FCM": key, "SHORT": "changeme"})
	if got := e.Blob("FCM"); got != key {
		t.Fatalf("Blob = %q", got)
	}
	if got := e.OptionalBlob("SHORT"); got != "changeme" {
		t.Fatalf("OptionalBlob = %q", got)
	}
	if err := e.Err(); err != nil {
		t.Fatalf("blob must skip the strength rule: %v", err)
	}
	e.Secret("SHORT")
	if e.Err() == nil {
		t.Fatal("Secret must still apply the strength rule")
	}
}

func TestBlobRequiredAndOptional(t *testing.T) {
	e := FromMap(map[string]string{"APP_ENV": "local"})
	if e.OptionalBlob("NONE") != "" || e.Err() != nil {
		t.Fatalf("unset OptionalBlob must record nothing: %v", e.Err())
	}
	if e.Blob("NONE") != "" {
		t.Fatal("unset Blob must return empty")
	}
	if err := e.Err(); err == nil || !strings.Contains(err.Error(), "NONE is required") {
		t.Fatalf("Blob must be required, in dev too: %v", err)
	}
}

func TestBlobFromFileAndErrorsHideValue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fcm.json")
	const key = "{\n  \"private_key\": \"0123456789abcdef-not-real\"\n}"
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := FromMap(map[string]string{"APP_ENV": "production", "FCM_FILE": path})
	if got := e.Blob("FCM"); got != key {
		t.Fatalf("Blob from file = %q (inner newlines kept, trailing dropped)", got)
	}
	both := FromMap(map[string]string{"APP_ENV": "production", "FCM": key, "FCM_FILE": path})
	both.OptionalBlob("FCM")
	err := both.Err()
	if err == nil || strings.Contains(err.Error(), "not-real") {
		t.Fatalf("err = %v: must report the conflict without the value", err)
	}
}

func TestRedact(t *testing.T) {
	const (
		blob   = `{"private_key":"0123456789abcdef-blob"}`
		secret = "0123456789abcdef0123456789abcdef-secret"
	)
	e := FromMap(map[string]string{"APP_ENV": "production", "B": blob, "S": secret, "P": "8080"})
	e.OptionalBlob("B")
	e.Secret("S")
	e.String("P", "")
	e.OptionalBlob("UNSET") // empty values are never registered
	got := e.Redact("fcm init failed: bad key " + blob + " with " + secret + " on 8080")
	if strings.Contains(got, "0123456789abcdef") {
		t.Fatalf("secret leaked: %q", got)
	}
	if want := "fcm init failed: bad key [REDACTED] with [REDACTED] on 8080"; got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
	if FromMap(nil).Redact("plain") != "plain" {
		t.Fatal("no secrets read: text unchanged")
	}
}

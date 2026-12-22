// Package config reads service configuration from the environment and
// reports every problem at once instead of failing on the first one.
//
//	env := config.FromOS()
//	port := env.String("PORT", "8080")
//	ttl := env.Duration("TOKEN_TTL", time.Hour)
//	fcm := env.OptionalBlob("FCM_CREDENTIALS") // JSON key, no strength rule
//	if err := env.Err(); err != nil { ... }
//
// Every variable can also come from a file: when NAME is unset and
// NAME_FILE names a file, its content (without the trailing newline) is the
// value. That is how Docker and Kubernetes secrets are mounted, and it keeps
// secrets out of the process environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/internal/secrets"
)

// Env reads typed values and collects errors.
type Env struct {
	get    func(string) string
	appEnv string
	errs   []error
	files  map[string]string // NAME -> value read from NAME_FILE (read once)
	// secret holds every value read through Secret, OptionalSecret, Blob
	// or OptionalBlob, so Redact can strip them from text before it is
	// logged.
	secret []string
}

// New builds an Env over getenv (os.Getenv, a map lookup in tests, ...).
func New(getenv func(string) string) *Env {
	if getenv == nil {
		getenv = os.Getenv
	}
	e := &Env{get: getenv, files: map[string]string{}}
	e.appEnv = strings.ToLower(strings.TrimSpace(getenv("APP_ENV")))
	if e.appEnv == "" {
		e.appEnv = "production"
	}
	return e
}

// FromOS reads the process environment.
func FromOS() *Env { return New(os.Getenv) }

// FromMap reads a fixed map (tests).
func FromMap(m map[string]string) *Env {
	return New(func(k string) string { return m[k] })
}

// AppEnv is APP_ENV lower-cased; empty or unset means "production".
func (e *Env) AppEnv() string { return e.appEnv }

// Dev reports APP_ENV=local or APP_ENV=test. Every relaxation the kit makes
// (plain HTTP, in-memory stores, weak secrets) is gated on this, and any
// other value, including a typo, is treated as production.
func (e *Env) Dev() bool { return e.appEnv == "local" || e.appEnv == "test" }

// raw is the trimmed value of name, or the content of the file NAME_FILE
// names. Setting both is an error (which one wins would be a guess); an
// unreadable file is an error that names the variable, never the content.
func (e *Env) raw(name string) string {
	v := strings.TrimSpace(e.get(name))
	path := strings.TrimSpace(e.get(name + "_FILE"))
	if path == "" {
		return v
	}
	if cached, ok := e.files[name]; ok {
		return cached
	}
	e.files[name] = ""
	if v != "" {
		e.fail("config: set %s or %s_FILE, not both", name, name)
		return ""
	}
	b, err := os.ReadFile(path) // #nosec G304 -- the path is the operator's own configuration
	if err != nil {
		e.fail("config: %s_FILE: cannot read the file", name)
		return ""
	}
	e.files[name] = strings.TrimRight(string(b), "\r\n")
	return e.files[name]
}

func (e *Env) fail(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

// String returns the value of name or def when unset.
func (e *Env) String(name, def string) string {
	if v := e.raw(name); v != "" {
		return v
	}
	return def
}

// Required returns the value of name and records an error when it is unset.
func (e *Env) Required(name string) string {
	v := e.raw(name)
	if v == "" {
		e.fail("config: %s is required", name)
	}
	return v
}

// RequiredInProd is Required outside dev and String(name, "") in dev.
func (e *Env) RequiredInProd(name string) string {
	if e.Dev() {
		return e.raw(name)
	}
	return e.Required(name)
}

// keep registers v for Redact (empty values and repeats are skipped).
func (e *Env) keep(v string) {
	if v == "" {
		return
	}
	for _, s := range e.secret {
		if s == v {
			return
		}
	}
	e.secret = append(e.secret, v)
}

// Secret is Required plus the shared-secret strength rule (secrets.Check):
// outside dev a secret must be long enough and must not be a placeholder.
// Error messages name the variable, never the value.
func (e *Env) Secret(name string) string {
	v := e.Required(name)
	if v == "" {
		return ""
	}
	e.keep(v)
	if err := secrets.Check(name, v, e.appEnv); err != nil {
		e.errs = append(e.errs, err)
	}
	return v
}

// OptionalSecret applies the strength rule only when the value is set.
func (e *Env) OptionalSecret(name string) string {
	v := e.raw(name)
	if v == "" {
		return ""
	}
	e.keep(v)
	if err := secrets.Check(name, v, e.appEnv); err != nil {
		e.errs = append(e.errs, err)
	}
	return v
}

// Blob reads a required secret that is not a shared password: a
// service-account JSON, an FCM or APNs key, a PEM block. The value is
// usually mounted as a file (NAME_FILE). Unlike Secret it skips the
// strength rule (length, placeholders), which means nothing for structured
// credentials; like Secret, an error names the variable and never the
// value, and the value is registered for Redact. Unset records an error,
// in dev too.
func (e *Env) Blob(name string) string {
	v := e.Required(name)
	e.keep(v)
	return v
}

// OptionalBlob is Blob without the requirement: unset returns "" and
// records nothing.
func (e *Env) OptionalBlob(name string) string {
	v := e.raw(name)
	e.keep(v)
	return v
}

// Redact returns s with every value read through Secret, OptionalSecret,
// Blob or OptionalBlob replaced by "[REDACTED]", longest first. Use it on
// text that may echo configuration (a client library's error, a dump of
// options) before it reaches a log line. It matches whole values only: a
// fragment of a blob, such as one field of a JSON key, is not caught, so
// it complements logx's key-based redaction rather than replacing it.
func (e *Env) Redact(s string) string {
	vals := append([]string(nil), e.secret...)
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	return s
}

// Int returns name parsed as an int, or def when unset.
func (e *Env) Int(name string, def int) int {
	v := e.raw(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.fail("config: %s must be an integer", name)
		return def
	}
	return n
}

// Bool returns name parsed with strconv.ParseBool, or def when unset.
func (e *Env) Bool(name string, def bool) bool {
	v := e.raw(name)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.fail("config: %s must be a boolean", name)
		return def
	}
	return b
}

// Duration returns name parsed with time.ParseDuration, or def when unset.
func (e *Env) Duration(name string, def time.Duration) time.Duration {
	v := e.raw(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.fail("config: %s must be a duration such as 30s or 5m", name)
		return def
	}
	return d
}

// List splits a comma-separated value, dropping empty items.
func (e *Env) List(name string, def ...string) []string {
	v := e.raw(name)
	if v == "" {
		return def
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Check records err (when non-nil) as a configuration error. Use it for
// cross-field rules.
func (e *Env) Check(err error) {
	if err != nil {
		e.errs = append(e.errs, err)
	}
}

// Err returns every recorded problem joined, or nil.
func (e *Env) Err() error { return errors.Join(e.errs...) }

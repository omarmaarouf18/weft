// Package logx builds the structured logger every service uses: JSON in
// production, readable text in dev, always tagged with the service name, and
// with secret-looking attributes redacted, and signed tokens redacted
// wherever they appear in a message, a string or an error.
package logx

import (
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/omarmaarouf18/weft/kit/redact"
)

// Options configures New.
type Options struct {
	Service string
	Dev     bool
	Level   string // debug | info | warn | error (default info)
	Output  io.Writer
}

// sensitiveKeys are attribute keys whose values are never logged.
var sensitiveKeys = []string{"password", "secret", "token", "authorization", "cookie", "otp", "api_key", "apikey", "private_key"}

// New builds a logger and installs it as slog's default so packages that
// log through slog (or the standard log package) share the format.
func New(o Options) *slog.Logger {
	out := o.Output
	if out == nil {
		out = os.Stdout
	}
	ho := &slog.HandlerOptions{Level: parseLevel(o.Level), ReplaceAttr: replaceAttr}
	var h slog.Handler
	if o.Dev {
		h = slog.NewTextHandler(out, ho)
	} else {
		h = slog.NewJSONHandler(out, ho)
	}
	l := slog.New(h)
	if o.Service != "" {
		l = l.With(slog.String("service", o.Service))
	}
	slog.SetDefault(l)
	return l
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func replaceAttr(_ []string, a slog.Attr) slog.Attr {
	k := strings.ToLower(a.Key)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return slog.String(a.Key, "[REDACTED]")
		}
	}
	if (strings.HasSuffix(k, "uri") || strings.HasSuffix(k, "url") || strings.HasSuffix(k, "dsn")) && a.Value.Kind() == slog.KindString {
		return slog.String(a.Key, redact.Tokens(redact.RedactURI(a.Value.String())))
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, redact.Tokens(a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok && err != nil {
			if s := errorText(err); redact.Tokens(s) != s {
				return slog.String(a.Key, redact.Tokens(s))
			}
		}
	}
	return a
}

// errorText is err.Error(), or "" when that panics: slog itself survives
// logging a nil pointer kept in an error, and this must not change that.
func errorText(err error) (s string) {
	defer func() {
		if recover() != nil {
			s = ""
		}
	}()
	return err.Error()
}

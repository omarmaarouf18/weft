// Package logsafe logs messages that contain values from clients or from
// other services (emails, ids, tokens' prefixes) without letting them forge
// log lines. The service's slog logger (the default one after service.New)
// writes the result.
package logsafe

import (
	"fmt"
	"log/slog"
	"strings"
)

// Clean removes line breaks from s.
func Clean(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
}

// Printf formats like fmt.Sprintf with every string, error and Stringer
// argument cleaned of line breaks, and logs the result at the level its
// text implies: ERROR, FAIL and CRITICAL log as errors, the rest as info.
func Printf(format string, args ...any) {
	clean := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case string:
			clean[i] = Clean(v)
		case error:
			clean[i] = Clean(v.Error())
		case fmt.Stringer:
			clean[i] = Clean(v.String())
		default:
			clean[i] = a
		}
	}
	msg := Clean(fmt.Sprintf(format, clean...))
	switch {
	case strings.Contains(msg, "ERROR"), strings.Contains(msg, "FAIL"), strings.Contains(msg, "CRITICAL"):
		slog.Error(msg)
	default:
		slog.Info(msg)
	}
}

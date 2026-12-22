package main

import "strings"

// clean removes line breaks from a value that came from a client or another
// service before it is logged, so a crafted identifier cannot forge a log
// line. (slog's handlers quote such values already; this keeps the plain-text
// logs of any handler single-line and is what code scanning recognises.)
func clean(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
}

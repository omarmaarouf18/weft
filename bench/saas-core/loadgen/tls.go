package main

import "crypto/tls"

// insecureTLS skips certificate verification. Only reachable through the -insecure flag, for a
// staging stack signed by its own CA.
func insecureTLS() *tls.Config { return &tls.Config{InsecureSkipVerify: true} } //nolint:gosec // opt-in flag, staging only

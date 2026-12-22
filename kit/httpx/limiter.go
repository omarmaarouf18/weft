package httpx

import (
	"net/http"
	"strings"
)

// GetIP extracts the client IP, preferring X-Forwarded-For, then X-Real-IP,
// then the connection's remote address.
// It trusts X-Forwarded-For only because the gateway overwrites that header
// with the address it saw (services/gateway); a service that is reachable
// without the gateway in front must not use GetIP to identify clients.
func GetIP(r *http.Request) string {
	var ip string
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		ip = strings.TrimSpace(parts[0])
	} else if rip := r.Header.Get("X-Real-IP"); rip != "" {
		ip = rip
	} else {
		ip = r.RemoteAddr
	}

	if strings.Contains(ip, "]") {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
		ip = strings.Trim(ip, "[]")
	} else {
		if count := strings.Count(ip, ":"); count == 1 {
			if idx := strings.LastIndex(ip, ":"); idx != -1 {
				ip = ip[:idx]
			}
		}
	}
	return ip
}

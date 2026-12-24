package main

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// trustedProxies are the addresses of the TLS terminator in front of the
// gateway (Caddy, a load balancer): only they may report the real client in
// X-Forwarded-For. Entries are single IPs or CIDR ranges.
type trustedProxies []netip.Prefix

// parseTrustedProxies reads "127.0.0.1,::1,172.16.0.0/12".
func parseTrustedProxies(list []string) (trustedProxies, error) {
	var out trustedProxies
	for _, entry := range list {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("TRUSTED_PROXY_IPS: %q is not a CIDR range", entry)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("TRUSTED_PROXY_IPS: %q is not an IP address", entry)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

func (t trustedProxies) contains(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range t {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// peerAddr is the address of the connection r arrived on.
func peerAddr(r *http.Request) (netip.Addr, string) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimSpace(host)
	if i := strings.IndexByte(host, '%'); i >= 0 { // IPv6 zone
		host = host[:i]
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, host
	}
	return a.Unmap(), a.Unmap().String()
}

// clientIP is the address the request came from, or, when that address is a
// trusted proxy, the client address the proxies reported in X-Forwarded-For.
//
// Every proxy appends the address it saw, so the header is believed from the
// right: trusted addresses are skipped and the first other one is the client.
// What stands left of it came from the client and is never read. When every
// entry is trusted the leftmost one is the client. An entry that is not an IP
// address, met before the client was found, means the peer address is used.
func (t trustedProxies) clientIP(r *http.Request) string {
	peer, raw := peerAddr(r)
	if !peer.IsValid() || !t.contains(peer) {
		return raw
	}
	client := raw
	// A proxy may add its own header line instead of extending the last one.
	lines := r.Header.Values("X-Forwarded-For")
	for i := len(lines) - 1; i >= 0; i-- {
		rest, more := lines[i], true
		for more {
			cut := strings.LastIndexByte(rest, ',')
			entry := strings.TrimSpace(rest[cut+1:])
			if more = cut >= 0; more {
				rest = rest[:cut]
			}
			a, err := netip.ParseAddr(entry)
			// A zone is free text: it would let one address pass as many.
			if err != nil || a.Zone() != "" {
				return raw
			}
			client = a.Unmap().String()
			if !t.contains(a) {
				return client
			}
		}
	}
	return client
}

func isLoopback(ip string) bool { return ip == "127.0.0.1" || ip == "::1" }

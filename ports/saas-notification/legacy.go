package main

import (
	"net/http"

	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// legacyToken makes the client send X-Internal-Token on every call. It is a
// migration shim for the time auth-service is still the original service,
// which recognises its internal callers by that token (the weft chat service
// is the only certificate it knows). Leave LEGACY_INTERNAL_TOKEN unset once
// auth-service runs on weft: the port is then identified by its certificate.
func legacyToken(token string) func(*svcclient.Options) {
	return func(o *svcclient.Options) {
		if token == "" {
			return
		}
		base := http.DefaultTransport.(*http.Transport).Clone()
		base.MaxIdleConnsPerHost = 32
		o.Transport = tokenTransport{base: tlsx.Transport(base, o.TLS), token: token}
	}
}

type tokenTransport struct {
	base  http.RoundTripper
	token string
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Internal-Token", t.token)
	return t.base.RoundTrip(r)
}

package main

import (
	"crypto/tls"
	"errors"
	"strings"

	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// internalServerName is the name saas-net callers (the reviewer console,
// auth-service) dial: https://api-gateway:<port>. A client that asks for it
// gets the internal certificate, signed by the internal CA, so it can verify
// the gateway's admin routes; everyone else, Caddy's edge hop included, gets
// the external certificate.
const internalServerName = "api-gateway"

// dualCertTLS serves one listener with two identities. Clients may present a
// certificate (never required, so browsers and the edge are unaffected); one
// that is presented must chain to the internal CA, and the route guards
// (ServicesOnly) read the verified name from it.
func dualCertTLS(external, internal *tls.Config) (*tls.Config, error) {
	if len(external.Certificates) == 0 || len(internal.Certificates) == 0 {
		return nil, errors.New("api-gateway: both the external and the internal certificate are needed")
	}
	ext, in := external.Certificates[0], internal.Certificates[0]
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  internal.ClientCAs,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if strings.EqualFold(hello.ServerName, internalServerName) {
				return &in, nil
			}
			return &ext, nil
		},
	}, nil
}

// listenerTLS replaces the kit's public listener config (server-only TLS with
// PUBLIC_TLS_CERT_PATH) by the dual-certificate one. Outside dev the listener
// must be TLS: the edge proxy calls it over https.
func listenerTLS(s *service.Service) error {
	if s.ServerTLS == nil {
		if s.Config.Dev {
			return nil
		}
		return errors.New("config: PUBLIC_TLS_CERT_PATH and PUBLIC_TLS_KEY_PATH are required (the external certificate the edge proxy verifies)")
	}
	internal, err := tlsx.ServerConfig(s.Config.TLS, s.Config.Dev)
	if err != nil {
		return err
	}
	if internal == nil { // dev without the internal pair: the external certificate for everyone
		return nil
	}
	cfg, err := dualCertTLS(s.ServerTLS, internal)
	if err != nil {
		return err
	}
	s.ServerTLS = cfg
	return nil
}

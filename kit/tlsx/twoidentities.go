package tlsx

import (
	"crypto/tls"
	"errors"
	"strings"
)

// TwoIdentities builds the server configuration of one listener with two
// certificates: a client that asks for internalName (SNI) is served the
// internal certificate, everyone else the external one. Client certificates
// are never required, so browsers and an edge proxy are unaffected; one that
// is presented must chain to the internal CA (internal.ClientCAs) and is then
// readable with PeerName, which is what service route guards use.
//
// external and internal are server configurations as ServerConfig returns
// them; each must carry a certificate. The mutual one is internal.
func TwoIdentities(external, internal *tls.Config, internalName string) (*tls.Config, error) {
	if external == nil || internal == nil || len(external.Certificates) == 0 || len(internal.Certificates) == 0 {
		return nil, errors.New("tlsx: both the external and the internal certificate are needed")
	}
	if internalName == "" {
		return nil, errors.New("tlsx: the internal name is required")
	}
	ext, in := external.Certificates[0], internal.Certificates[0]
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  internal.ClientCAs,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if strings.EqualFold(hello.ServerName, internalName) {
				return &in, nil
			}
			return &ext, nil
		},
	}, nil
}

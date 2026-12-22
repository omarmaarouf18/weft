package testutil

import (
	"crypto/tls"
	"crypto/x509"
)

// PeerState is the TLS state of a connection whose client certificate the
// server verified and that names the service name, as tlsx.PeerName reads
// it. Set it as a request's TLS field to play that service in a handler
// test without real certificates.
func PeerState(name string) *tls.ConnectionState {
	leaf := &x509.Certificate{DNSNames: []string{name}}
	return &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
}

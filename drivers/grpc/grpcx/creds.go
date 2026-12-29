package grpcx

import (
	"context"
	"crypto/tls"
	"net"

	"google.golang.org/grpc/credentials"

	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// clientCreds is credentials.NewTLS with the certificate and CA files as they
// are at each handshake (tlsx.Current), so a renewed certificate is used on
// the next connection without a restart.
type clientCreds struct {
	credentials.TransportCredentials // built from cfg as it was at Dial: Info and the server side
	cfg                              *tls.Config
}

func newClientCreds(cfg *tls.Config) credentials.TransportCredentials {
	return clientCreds{TransportCredentials: credentials.NewTLS(cfg), cfg: cfg}
}

func (c clientCreds) ClientHandshake(ctx context.Context, authority string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return credentials.NewTLS(tlsx.Current(c.cfg)).ClientHandshake(ctx, authority, raw)
}

// Clone keeps the reload: the embedded Clone would return plain TLS
// credentials.
func (c clientCreds) Clone() credentials.TransportCredentials { return newClientCreds(c.cfg.Clone()) }

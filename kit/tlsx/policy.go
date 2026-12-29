package tlsx

import (
	"crypto/tls"
	"errors"
	"fmt"
)

// Files names the PEM files a service uses for TLS. All three set means
// mutual TLS; Cert and Key without CA means server-only TLS; none means
// plain TCP.
type Files struct {
	Cert string
	Key  string
	CA   string
}

// Mode is the transport security a set of Files yields.
type Mode int

const (
	// Plain is unencrypted TCP. Allowed only in dev.
	Plain Mode = iota
	// ServerOnly is TLS without client certificates. Allowed only in dev.
	ServerOnly
	// Mutual is TLS with verified client certificates (the production mode).
	Mutual
)

func (m Mode) String() string {
	switch m {
	case Mutual:
		return "mtls"
	case ServerOnly:
		return "tls"
	default:
		return "plain"
	}
}

// ErrIncomplete reports a half-configured set of files (for example a
// certificate without its key), which is always a configuration mistake.
var ErrIncomplete = errors.New("tlsx: TLS files are incomplete (cert and key must be set together; CA needs cert and key)")

// Mode reports the transport mode the files describe.
func (f Files) Mode() (Mode, error) {
	switch {
	case f.Cert == "" && f.Key == "" && f.CA == "":
		return Plain, nil
	case f.Cert != "" && f.Key != "" && f.CA != "":
		return Mutual, nil
	case f.Cert != "" && f.Key != "" && f.CA == "":
		return ServerOnly, nil
	default:
		return Plain, ErrIncomplete
	}
}

// ServerConfig applies the one transport policy every service follows:
// outside dev only mutual TLS is accepted; in dev any complete mode is.
// A nil config with a nil error means "serve plain HTTP". Give the config to a
// listener through Listening, so that renewed files are used without a restart.
func ServerConfig(f Files, dev bool) (*tls.Config, error) {
	mode, err := f.Mode()
	if err != nil {
		return nil, err
	}
	if mode != Mutual && !dev {
		return nil, fmt.Errorf("tlsx: %s transport is not permitted outside dev; set TLS_CERT_PATH, TLS_KEY_PATH and TLS_CA_PATH", mode)
	}
	switch mode {
	case Mutual:
		c, err := LoadServerTLSConfig(f.Cert, f.Key, f.CA)
		if err != nil {
			return nil, err
		}
		return serverSide(c, f)
	case ServerOnly:
		cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			return nil, fmt.Errorf("tlsx: load key pair: %w", err)
		}
		return serverSide(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, f)
	default:
		return nil, nil
	}
}

// ClientConfig is the outbound side of the same policy: outside dev a client
// must present a certificate and verify the server against the CA. A nil
// config with a nil error means "plain HTTP is fine" (dev only). Use it through
// Transport (or Current, for each connection), so that renewed files
// are used without a restart.
func ClientConfig(f Files, dev bool) (*tls.Config, error) {
	mode, err := f.Mode()
	if err != nil {
		return nil, err
	}
	if mode != Mutual {
		if !dev {
			return nil, fmt.Errorf("tlsx: outbound calls require mutual TLS outside dev; set TLS_CERT_PATH, TLS_KEY_PATH and TLS_CA_PATH")
		}
		return nil, nil
	}
	c, err := LoadClientTLSConfig(f.Cert, f.Key, f.CA)
	if err != nil {
		return nil, err
	}
	return clientSide(c, f)
}

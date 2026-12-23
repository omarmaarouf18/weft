package trial

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"
)

// target is what smoke, run and watch need to reach a service: the flags are
// the same for a plain, a TLS and a mutual-TLS listener, so the original and
// the weft version are driven by one client.
type target struct {
	url, ca, cert, key string
	serverName         string
	insecure           bool
}

func (t *target) flags(fs *flag.FlagSet) {
	fs.StringVar(&t.url, "url", "", "base URL of the service (instead of base_url in the fixtures)")
	fs.StringVar(&t.ca, "ca", "", "PEM file with the CA that signed the service's certificate")
	fs.StringVar(&t.cert, "cert", "", "PEM client certificate, for a service that asks for one (weft outside dev)")
	fs.StringVar(&t.key, "key", "", "PEM key of -cert")
	fs.StringVar(&t.serverName, "server-name", "", "name expected in the service's certificate, when it is not the host in the URL")
	fs.BoolVar(&t.insecure, "insecure", false, "skip TLS verification (staging only; prefer -ca)")
}

func (t *target) client(timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // a proxy on the way would be measured as part of the service
	tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.MaxConnsPerHost = 4096, 4096, 0
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: t.serverName, InsecureSkipVerify: t.insecure} // #nosec G402 -- opt-in flag, staging only
	if t.ca != "" {
		pem, err := os.ReadFile(t.ca)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("-ca %s holds no PEM certificate", t.ca)
		}
	}
	if (t.cert == "") != (t.key == "") {
		return nil, errors.New("-cert and -key go together")
	}
	if t.cert != "" {
		pair, err := tls.LoadX509KeyPair(t.cert, t.key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	tr.TLSClientConfig = cfg
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

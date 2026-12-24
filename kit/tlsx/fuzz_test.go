package tlsx

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/url"
	"testing"
	"time"
)

// FuzzPeerName feeds PeerName whatever certificate crypto/x509 can parse. The
// name decides which internal routes a caller may use, so it must come from
// the verified leaf only: never from a certificate the handshake did not
// verify, and never from an issuer in the chain.
func FuzzPeerName(f *testing.F) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	spiffe, _ := url.Parse("spiffe://weft/orders")
	for _, c := range []x509.Certificate{
		{Subject: pkix.Name{CommonName: "orders"}, DNSNames: []string{"orders", "orders.internal"}},
		{Subject: pkix.Name{CommonName: "gateway"}, DNSNames: []string{"orders"}},
		{Subject: pkix.Name{CommonName: "orders"}},
		{Subject: pkix.Name{CommonName: "orders"}, URIs: []*url.URL{spiffe}},
		{DNSNames: []string{"*.internal"}},
		{Subject: pkix.Name{Organization: []string{"no name at all"}}},
	} {
		c.SerialNumber = big.NewInt(1)
		c.NotBefore, c.NotAfter = time.Unix(1_700_000_000, 0), time.Unix(1_800_000_000, 0)
		der, err := x509.CreateCertificate(nil, &c, &c, key.Public(), key)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(der)
	}
	f.Add([]byte{})
	issuer := &x509.Certificate{Subject: pkix.Name{CommonName: "internal-ca"}, DNSNames: []string{"internal-ca"}}
	f.Fuzz(func(t *testing.T, der []byte) {
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			return
		}
		if got := PeerName(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}); got != "" {
			t.Fatalf("an unverified certificate names the peer %q", got)
		}
		want := leaf.Subject.CommonName
		if len(leaf.DNSNames) > 0 {
			want = leaf.DNSNames[0]
		}
		got := PeerName(&tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{leaf, issuer},
			VerifiedChains:   [][]*x509.Certificate{{leaf, issuer}},
		})
		if got != want {
			t.Fatalf("PeerName = %q, want %q", got, want)
		}
	})
}

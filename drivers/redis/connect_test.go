package redis_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// A URI go-redis cannot read used to be dialled as if it were an address:
// the password came back in the dial error, and rediss:// lost its TLS.
func TestMistypedURIIsRefusedWithoutQuotingIt(t *testing.T) {
	for _, uri := range []string{
		"rediss//app:s3cret@cache:6379/0",
		"redis:/app:s3cret@cache:6379",
		"redis://app:s3cret@cache:6379/not-a-db",
		"redis://app:s3cret@cache:port",
		"redis://app:s3cret%zz@cache:6379",
		"app:s3cret@cache:6379",
		"http://app:s3cret@cache:6379",
		"s3cret", ":s3cret", "app:s3cret",
		"redis://app:s3cret@cache:6379?nonsense=s3cret",
	} {
		for name, o := range map[string]weftredis.ConnectOptions{
			"single":   {URI: uri},
			"sentinel": {URI: uri, SentinelAddrs: []string{"127.0.0.1:1"}},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err := weftredis.Connect(ctx, o)
			cancel()
			if err == nil || !strings.Contains(err.Error(), "REDIS_URI is not valid") || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%s %s: err = %v", name, uri, err)
			}
		}
		_, err := newService(t, map[string]string{"REDIS_URI": uri}, weftredis.New())
		if err == nil || !strings.Contains(err.Error(), "REDIS_URI is not valid") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("start-up with %s: err = %v", uri, err)
		}
	}
}

// tlsConfig is a server certificate for 127.0.0.1 nobody trusts (clients use
// skip_verify).
func tlsConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
}

// sentinelFor is a TLS Sentinel that names master, and only TLS.
func sentinelFor(t *testing.T, master *miniredis.Miniredis) string {
	t.Helper()
	s, err := miniredis.RunTLS(tlsConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Server().Register("SENTINEL", func(c *server.Peer, _ string, args []string) {
		if len(args) > 0 && strings.EqualFold(args[0], "get-master-addr-by-name") {
			c.WriteStrings([]string{master.Host(), master.Port()})
			return
		}
		c.WriteLen(0)
	}); err != nil {
		t.Fatal(err)
	}
	return s.Addr()
}

// With Sentinel, everything the URI says about the connection must hold: TLS,
// the ACL user and the database. Only the password used to be read.
func TestSentinelFollowsTheWholeURI(t *testing.T) {
	master, err := miniredis.RunTLS(tlsConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	master.RequireUserAuth("app", "s3cret")
	c, err := weftredis.Connect(context.Background(), weftredis.ConnectOptions{
		URI: "rediss://app:s3cret@cache.internal:6379/3?skip_verify=true", SentinelAddrs: []string{sentinelFor(t, master)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Set(context.Background(), "k", "v", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if v, err := master.DB(3).Get("k"); err != nil || v != "v" {
		t.Fatalf("database 3 has k = %q, %v", v, err)
	}
}

func TestPlaintextIsRefusedOutsideDev(t *testing.T) {
	check := func(env map[string]string) error {
		m := map[string]string{"APP_ENV": "production"}
		for k, v := range env {
			m[k] = v
		}
		_, err := service.New("orders", service.WithGetenv(envOf(m)), service.WithRegistry(obs.NewRegistry()), service.With(weftredis.New()))
		return err // never nil: the TLS files are missing
	}
	const want = "REDIS_URI must use TLS"
	for name, c := range map[string]struct {
		env     map[string]string
		refused bool
	}{
		"redis://":              {map[string]string{"REDIS_URI": "redis://:s3cret@cache:6379"}, true},
		":port":                 {map[string]string{"REDIS_URI": ":6379"}, true},
		"host:port":             {map[string]string{"REDIS_URI": "cache:6379"}, true},
		"sentinel only":         {map[string]string{"REDIS_SENTINEL_ADDRS": "s1:26379"}, true},
		"sentinel, redis://":    {map[string]string{"REDIS_SENTINEL_ADDRS": "s1:26379", "REDIS_URI": "redis://cache:6379"}, true},
		"allowed explicitly":    {map[string]string{"REDIS_URI": "redis://cache:6379", "REDIS_ALLOW_PLAINTEXT": "true"}, false},
		"allowed with sentinel": {map[string]string{"REDIS_SENTINEL_ADDRS": "s1:26379", "REDIS_ALLOW_PLAINTEXT": "true"}, false},
		"rediss://":             {map[string]string{"REDIS_URI": "rediss://:s3cret@cache:6379"}, false},
		"sentinel, rediss://":   {map[string]string{"REDIS_SENTINEL_ADDRS": "s1:26379", "REDIS_URI": "rediss://cache:6379"}, false},
		"unix socket":           {map[string]string{"REDIS_URI": "unix:///run/redis.sock"}, false},
		"not configured":        {nil, false},
		"dev":                   {map[string]string{"APP_ENV": "local", "REDIS_URI": "redis://127.0.0.1:1"}, false},
	} {
		err := check(c.env)
		if err == nil {
			t.Fatalf("%s: started", name)
		}
		if got := strings.Contains(err.Error(), want); got != c.refused || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: refused = %v, want %v: %v", name, got, c.refused, err)
		}
	}
}

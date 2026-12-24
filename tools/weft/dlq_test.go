package main

import (
	"bytes"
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
	goredis "github.com/redis/go-redis/v9"
)

// deadLetter writes a dead letter the way drivers/redis does: the
// original fields (payload d, key k, headers h, publish time t) plus the
// original id, the group, the reason and the attempt.
func deadLetter(t *testing.T, rdb *goredis.Client, topic, id, group, data string) string {
	t.Helper()
	dl, err := rdb.XAdd(context.Background(), &goredis.XAddArgs{Stream: "bus:" + topic + ":dlq", Values: map[string]any{
		"d": data, "k": "key-" + id, "h": `{"traceparent":"00-x"}`, "t": "1765000000000",
		"id": id, "g": group, "r": "bad payload", "a": "5",
	}}).Result()
	if err != nil {
		t.Fatal(err)
	}
	return dl
}

func dlqEnv(mr *miniredis.Miniredis) func(string) string {
	return func(k string) string {
		if k == "REDIS_URI" {
			return "redis://" + mr.Addr()
		}
		return ""
	}
}

func runDLQText(t *testing.T, mr *miniredis.Miniredis, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runDLQ(context.Background(), args, dlqEnv(mr), &out)
	return out.String(), err
}

func TestDLQList(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	a := deadLetter(t, rdb, "orders", "1-0", "billing", `{"n":1}`)
	deadLetter(t, rdb, "orders", "2-0", "shipping", strings.Repeat("x", 300))

	out, err := runDLQText(t, mr, "list", "orders")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"bus:orders:dlq: 2 dead letter(s)",
		a + "\tid=1-0\tgroup=billing\tattempt=5\treason=\"bad payload\"\tdata=\"{\\\"n\\\":1}\"",
		"group=shipping",
		strings.Repeat("x", 200) + "...\"",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, strings.Repeat("x", 201)) {
		t.Error("the payload was not cut at 200 bytes")
	}

	out, err = runDLQText(t, mr, "list", "orders", "--group=shipping", "--limit", "5")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "group=billing") || !strings.Contains(out, "group=shipping") {
		t.Errorf("--group shipping:\n%s", out)
	}
	out, err = runDLQText(t, mr, "list", "orders", "--limit", "1")
	if err != nil || strings.Count(out, "\tid=") != 1 {
		t.Errorf("--limit 1: %v\n%s", err, out)
	}
}

func TestDLQReplay(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	ctx := context.Background()
	first := deadLetter(t, rdb, "orders", "1-0", "billing", "one")
	second := deadLetter(t, rdb, "orders", "2-0", "billing", "two")

	out, err := runDLQText(t, mr, "replay", "orders", "--id", first)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "1 dead letter(s) replayed to bus:orders") {
		t.Errorf("output:\n%s", out)
	}
	msgs, err := rdb.XRange(ctx, "bus:orders", "-", "+").Result()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("stream after replay: %v %v", msgs, err)
	}
	// The original fields go back; the dead-letter fields do not.
	want := map[string]any{"d": "one", "k": "key-1-0", "h": `{"traceparent":"00-x"}`, "t": "1765000000000"}
	if len(msgs[0].Values) != len(want) {
		t.Errorf("replayed fields = %v, want %v", msgs[0].Values, want)
	}
	for k, v := range want {
		if msgs[0].Values[k] != v {
			t.Errorf("replayed %s = %v, want %v", k, msgs[0].Values[k], v)
		}
	}
	left, _ := rdb.XRange(ctx, "bus:orders:dlq", "-", "+").Result()
	if len(left) != 1 || left[0].ID != second {
		t.Fatalf("dead letters after replaying %s: %v", first, left)
	}

	// An id that is not a dead letter replays nothing and says so.
	if _, err := runDLQText(t, mr, "replay", "orders", "--id", second+","+"9-9"); err == nil || !strings.Contains(err.Error(), "nothing was replayed") {
		t.Fatalf("unknown id: %v", err)
	}
	if n, _ := rdb.XLen(ctx, "bus:orders:dlq").Result(); n != 1 {
		t.Fatalf("a failed replay removed dead letters: %d left", n)
	}

	if _, err := runDLQText(t, mr, "replay", "orders", "--all"); err != nil {
		t.Fatal(err)
	}
	if n, _ := rdb.XLen(ctx, "bus:orders:dlq").Result(); n != 0 {
		t.Fatalf("--all left %d dead letters", n)
	}
	if n, _ := rdb.XLen(ctx, "bus:orders").Result(); n != 2 {
		t.Fatalf("stream holds %d messages after --all, want 2", n)
	}
}

// --group narrows a replay to the dead letters of one group.
func TestDLQReplayGroup(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	deadLetter(t, rdb, "orders", "1-0", "billing", "one")
	keep := deadLetter(t, rdb, "orders", "2-0", "shipping", "two")
	if _, err := runDLQText(t, mr, "replay", "orders", "--all", "--group", "billing"); err != nil {
		t.Fatal(err)
	}
	left, _ := rdb.XRange(context.Background(), "bus:orders:dlq", "-", "+").Result()
	if len(left) != 1 || left[0].ID != keep {
		t.Fatalf("dead letters left: %v", left)
	}
}

func TestDLQRefusesBadInput(t *testing.T) {
	mr := miniredis.RunT(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "usage"},
		{[]string{"purge", "orders"}, "usage"},
		{[]string{"list", "bad topic"}, "may contain only"},
		{[]string{"replay", "orders"}, "needs --id or --all"},
		{[]string{"replay", "orders", "--all", "--id", "1-0"}, "needs --id or --all"},
		{[]string{"list", "orders", "--all"}, "--all needs a value"},
		{[]string{"list", "orders", "--id", "1-0"}, "unknown flag --id"},
		{[]string{"list", "orders", "--limit", "0"}, "must be positive"},
		{[]string{"list", "orders", "--group"}, "needs a value"},
	} {
		if _, err := runDLQText(t, mr, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: error %v, want it to mention %q", c.args, err, c.want)
		}
	}
	var out bytes.Buffer
	err := runDLQ(context.Background(), []string{"list", "orders"}, func(string) string { return "" }, &out)
	if err == nil || !strings.Contains(err.Error(), "REDIS_URI") {
		t.Errorf("no Redis configured: %v", err)
	}
}

// weft dlq goes through the command line like the other commands.
func TestDLQFromTheCommandLine(t *testing.T) {
	mr := miniredis.RunT(t)
	t.Setenv("REDIS_URI", "redis://"+mr.Addr())
	t.Setenv("REDIS_SENTINEL_ADDRS", "")
	var out bytes.Buffer
	if err := runWith([]string{"dlq", "list", "orders"}, t.TempDir(), &out, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "bus:orders:dlq: 0 dead letter(s)") {
		t.Fatalf("output:\n%s", out.String())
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

// weft dlq reads the same variables as the services, so it must connect the
// same way: refuse what they refuse, and follow the whole URI with Sentinel.
func TestDLQConnectsLikeTheDriver(t *testing.T) {
	envOf := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, m := range []map[string]string{
		{"REDIS_URI": "rediss//app:s3cret@cache:6379"},
		{"REDIS_URI": "app:s3cret@cache:6379"},
		{"REDIS_URI": "app:s3cret@cache:6379", "REDIS_SENTINEL_ADDRS": "127.0.0.1:1"},
	} {
		if _, err := dlqClient(context.Background(), envOf(m)); err == nil || !strings.Contains(err.Error(), "REDIS_URI is not valid") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%v: err = %v", m, err)
		}
	}
	master, err := miniredis.RunTLS(tlsConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	master.RequireUserAuth("app", "s3cret")
	rdb, err := dlqClient(context.Background(), envOf(map[string]string{
		"REDIS_URI": "rediss://app:s3cret@cache.internal:6379/3?skip_verify=true", "REDIS_SENTINEL_ADDRS": sentinelFor(t, master),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if err := rdb.Set(context.Background(), "k", "v", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if v, err := master.DB(3).Get("k"); err != nil || v != "v" {
		t.Fatalf("database 3 has k = %q, %v", v, err)
	}
}

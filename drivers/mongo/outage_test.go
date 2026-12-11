package mongo_test

// Outage test: what a service on this driver does while MongoDB is
// unreachable, and whether it recovers when it is back without a restart.
//
// MongoDB is the datastore, not a security check, so "fail closed" here
// means the service does not pretend: readiness goes red so the load
// balancer drains the instance, liveness stays green so the orchestrator
// does not restart it, every operation returns an error within its own
// deadline (nothing is acknowledged that was not written), and the same
// client works again when the server returns.
//
// It runs when TEST_MONGO_URI points at a server (CI) and talks to it
// through a faultProxy, which stands in for the server process being killed
// and started again (see faultproxy_test.go).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// eventually polls cond every 100 ms until it holds or d passes.
func eventually(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return cond()
}

// proxiedURI points TEST_MONGO_URI (credentials and options kept) at a
// proxy in front of its server. directConnection stops the client from
// swapping the proxy for the server's own advertised address.
func proxiedURI(t *testing.T) (string, *faultProxy) {
	t.Helper()
	raw := os.Getenv("TEST_MONGO_URI")
	if raw == "" {
		t.Skip("TEST_MONGO_URI not set (CI runs this against a real MongoDB)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("TEST_MONGO_URI: %v", err)
	}
	target := u.Host
	if u.Port() == "" {
		target += ":27017"
	}
	p := newFaultProxy(t, target)
	u.Host = p.Addr()
	if u.Path == "" {
		u.Path = "/" // MongoDB wants a slash before the options
	}
	q := u.Query()
	q.Set("directConnection", "true")
	u.RawQuery = q.Encode()
	return u.String(), p
}

func TestOutageReadinessGoesRedAndRecovers(t *testing.T) {
	uri, proxy := proxiedURI(t)
	d := weftmongo.New(weftmongo.Required(), weftmongo.Database(testutil.ID("weft_outage")))
	s, err := newService(map[string]string{"MONGO_URI": uri}, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	h := s.Handler()
	probe := func(path string) (int, map[string]string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var body struct{ Checks map[string]string }
		_ = json.NewDecoder(rec.Body).Decode(&body)
		return rec.Code, body.Checks
	}
	coll := d.Database().Collection("outage")
	ctx := context.Background()
	t.Cleanup(func() { _ = d.Database().Drop(context.Background()) })

	if code, checks := probe("/readyz"); code != 200 || checks["mongo"] != "ok" {
		t.Fatalf("readyz with MongoDB up: %d %v", code, checks)
	}
	if _, err := coll.InsertOne(ctx, bson.M{"_id": "before", "n": 1}); err != nil {
		t.Fatalf("write with MongoDB up: %v", err)
	}

	proxy.Kill()
	start := time.Now()
	code, checks := probe("/readyz")
	if code != http.StatusServiceUnavailable || checks["mongo"] == "ok" || checks["mongo"] == "" {
		t.Fatalf("readyz with MongoDB down: %d %v, want 503 and a failed mongo check", code, checks)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("readiness probe took %v during the outage, want a prompt answer", took)
	}
	if code, _ := probe("/healthz"); code != 200 {
		t.Fatalf("healthz with MongoDB down: %d, want 200 (a restart would not help)", code)
	}
	// No operation is acknowledged without being written: it fails, within
	// the caller's deadline.
	octx, cancel := context.WithTimeout(ctx, 2*time.Second)
	start = time.Now()
	_, werr := coll.InsertOne(octx, bson.M{"_id": "during", "n": 2})
	cancel()
	if werr == nil {
		t.Fatal("write reported success while MongoDB was unreachable")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("write took %v to fail, want about the 2s deadline", took)
	}
	octx, cancel = context.WithTimeout(ctx, 2*time.Second)
	rerr := coll.FindOne(octx, bson.M{"_id": "before"}).Err()
	cancel()
	if rerr == nil {
		t.Fatal("read succeeded while MongoDB was unreachable")
	}

	// The same client, with no restart, serves again and nothing is lost.
	proxy.Start()
	if !eventually(40*time.Second, func() bool {
		code, checks = probe("/readyz")
		return code == 200
	}) {
		t.Fatalf("readyz never recovered after MongoDB came back: %d %v", code, checks)
	}
	var doc bson.M
	if err := coll.FindOne(ctx, bson.M{"_id": "before"}).Decode(&doc); err != nil {
		t.Fatalf("read after recovery: %v", err)
	}
	if _, err := coll.InsertOne(ctx, bson.M{"_id": "after", "n": 3}); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	if n, err := coll.CountDocuments(ctx, bson.M{}); err != nil || n != 2 {
		t.Fatalf("documents after recovery = %d, %v; want 2 (the failed write must not have landed)", n, err)
	}
}

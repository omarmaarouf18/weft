package version

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const goodURL = "https://github.com/o/r/releases/latest/download/app.apk"

// stores returns every Store to run the contract against: the in-memory one
// always, MongoDB when TEST_MONGO_URI is set (CI).
func stores(t *testing.T, ttl time.Duration) map[string]func(t *testing.T) (*Store, *mongo.Database) {
	out := map[string]func(t *testing.T) (*Store, *mongo.Database){
		"memory": func(*testing.T) (*Store, *mongo.Database) { return NewMemory(), nil },
	}
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Log("TEST_MONGO_URI unset: the MongoDB store is not exercised here (CI runs it)")
		return out
	}
	out["mongo"] = func(t *testing.T) (*Store, *mongo.Database) {
		ctx := context.Background()
		client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("gateway_test"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Drop(ctx); _ = client.Disconnect(ctx) })
		s, err := NewMongo(ctx, db, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return s, db
	}
	return out
}

func TestStoreContract(t *testing.T) {
	for name, mk := range stores(t, 0) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, _ := mk(t)
			c, err := s.GetConfig(ctx)
			if err != nil || c.ID != "global" || c.EnforceMinimumVersion || c.LatestVersion != "1.0.0" || c.Revision != 0 {
				t.Fatalf("default policy: %+v %v", c, err)
			}
			n := c
			n.LatestVersion, n.MinimumSupportedVersion, n.EnforceMinimumVersion, n.DownloadURL = "2.1.0", "2.0.0", true, goodURL
			u, err := s.UpdateConfig(ctx, n)
			if err != nil || u.Revision != 1 || u.LatestVersion != "2.1.0" || !u.EnforceMinimumVersion {
				t.Fatalf("update: %+v %v", u, err)
			}
			if got, _ := s.GetConfig(ctx); got.Revision != 1 || got.MinimumSupportedVersion != "2.0.0" || got.DownloadURL != goodURL {
				t.Errorf("read back: %+v", got)
			}
			if u, _ = s.UpdateConfig(ctx, n); u.Revision != 2 {
				t.Errorf("revision after a second update: %d", u.Revision)
			}
			for name, mut := range map[string]func(*PlatformVersions){
				"latest":  func(p *PlatformVersions) { p.LatestVersion = "x.y" },
				"minimum": func(p *PlatformVersions) { p.MinimumSupportedVersion = "" },
				"http":    func(p *PlatformVersions) { p.DownloadURL = "http://github.com/a" },
				"host":    func(p *PlatformVersions) { p.DownloadURL = "https://evil.example/a" },
			} {
				bad := n
				mut(&bad)
				if _, err := s.UpdateConfig(ctx, bad); err == nil || errors.Is(err, ErrPersist) {
					t.Errorf("%s: err = %v, want a validation error", name, err)
				}
			}
			if got, _ := s.GetConfig(ctx); got.Revision != 2 {
				t.Errorf("a refused update changed the policy: %+v", got)
			}
		})
	}
}

// TestMongoSeedsAndSharesPolicy covers what only MongoDB can show: the first
// start seeds the default policy, a second instance reads the first one's
// update, and the TTL decides when it does.
func TestMongoSeedsAndSharesPolicy(t *testing.T) {
	if os.Getenv("TEST_MONGO_URI") == "" {
		t.Skip("TEST_MONGO_URI unset (CI runs it)")
	}
	ctx := context.Background()
	name := testutil.ID("gateway_share")
	client, db, err := weftmongo.Connect(ctx, os.Getenv("TEST_MONGO_URI"), name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Drop(ctx); _ = client.Disconnect(ctx) })

	a, err := NewMongo(ctx, db, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := db.Collection(CollectionName).CountDocuments(ctx, bson.M{"_id": "global"}); n != 1 {
		t.Fatalf("seeded documents = %d", n)
	}
	cached, err := NewMongo(ctx, db, time.Hour) // a second instance, with a long TTL
	if err != nil {
		t.Fatal(err)
	}
	live, err := NewMongo(ctx, db, 0) // and one that reads every time
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := db.Collection(CollectionName).CountDocuments(ctx, bson.M{}); n != 1 {
		t.Fatalf("seeding twice left %d documents", n)
	}
	up := DefaultVersions()
	up.LatestVersion, up.DownloadURL = "9.0.0", goodURL
	if _, err := a.UpdateConfig(ctx, up); err != nil {
		t.Fatal(err)
	}
	if got, _ := live.GetConfig(ctx); got.LatestVersion != "9.0.0" {
		t.Errorf("ttl 0 instance sees %q", got.LatestVersion)
	}
	if got, _ := cached.GetConfig(ctx); got.LatestVersion != "1.0.0" {
		t.Errorf("an instance inside its TTL read MongoDB again: %q", got.LatestVersion)
	}
	// The instance that made the update sees it at once, whatever its TTL.
	if _, err := cached.UpdateConfig(ctx, up); err != nil {
		t.Fatal(err)
	}
	if got, _ := cached.GetConfig(ctx); got.LatestVersion != "9.0.0" {
		t.Errorf("after its own update: %q", got.LatestVersion)
	}
	// When MongoDB stops answering, the last policy is served and the gate
	// stays open. (A separate connection, closed here, stands for the outage.)
	client2, db2, err := weftmongo.Connect(ctx, os.Getenv("TEST_MONGO_URI"), name)
	if err != nil {
		t.Fatal(err)
	}
	down, err := NewMongo(ctx, db2, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = client2.Disconnect(ctx)
	if got, err := down.GetConfig(ctx); err != nil || got.LatestVersion != "9.0.0" {
		t.Errorf("MongoDB down: %+v %v", got, err)
	}
	if _, err := down.UpdateConfig(ctx, up); !errors.Is(err, ErrPersist) {
		t.Errorf("update with MongoDB down: %v, want ErrPersist", err)
	}
}

func TestValidateDownloadURL(t *testing.T) {
	for url, ok := range map[string]bool{
		goodURL: true, "https://play.google.com/store/apps/details?id=x": true, " https://GitHub.com/a ": true,
		"http://github.com/a": false, "https://github.com.evil.example/a": false, "https://evil.example/github.com": false,
		"ftp://github.com/a": false, "": false, "github.com/a": false, "https://github.com@evil.example/a": false,
	} {
		if err := ValidateDownloadURL(url); (err == nil) != ok {
			t.Errorf("ValidateDownloadURL(%q) = %v, want ok=%v", url, err, ok)
		}
	}
}

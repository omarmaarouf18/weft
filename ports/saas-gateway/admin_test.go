package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/adminaudit"
	"github.com/omarmaarouf18/weft/ports/saas-gateway/internal/version"
)

// TestPartialUpdateStartsFromTheStoredPolicy: an instance whose cache is
// older than another instance's change must not undo that change, and with
// MongoDB down it saves nothing.
func TestPartialUpdateStartsFromTheStoredPolicy(t *testing.T) {
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI unset (CI runs it)")
	}
	ctx := context.Background()
	client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("gateway_partial"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Drop(ctx); _ = client.Disconnect(ctx) })
	client2, db2, err := weftmongo.Connect(ctx, uri, db.Name())
	if err != nil {
		t.Fatal(err)
	}
	one, err := version.NewMongo(ctx, db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	two, err := version.NewMongo(ctx, db2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	a := &Admin{versions: two, audit: adminaudit.NewMemory(), log: log, events: httpx.NewAuditor("api-gateway", httpx.WithAuditOutput(io.Discard))}
	put := func(body string) (int, version.PlatformVersions) {
		t.Helper()
		w := httptest.NewRecorder()
		a.reviewerUpdate(w, httptest.NewRequest(http.MethodPut, "/admin/version", strings.NewReader(body)), "rev-1", "192.0.2.1")
		var m struct {
			Config version.PlatformVersions `json:"config"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m.Config
	}

	p := version.DefaultVersions()
	p.MinimumSupportedVersion, p.LatestVersion, p.EnforceMinimumVersion = "2.0.0", "2.0.0", true
	if _, err := one.UpdateConfig(ctx, p); err != nil {
		t.Fatal(err)
	}
	code, got := put(`{"latest_version":"2.1.0","reason":"ship 2.1"}`)
	if code != http.StatusOK || got.LatestVersion != "2.1.0" || got.MinimumSupportedVersion != "2.0.0" || !got.EnforceMinimumVersion {
		t.Fatalf("partial update: %d %+v, want the other instance's minimum and enforcement kept", code, got)
	}

	_ = client2.Disconnect(ctx)
	if code, _ := put(`{"latest_version":"9.0.0","reason":"x"}`); code != http.StatusServiceUnavailable {
		t.Errorf("MongoDB down: %d, want 503", code)
	}
	if c, err := one.Current(ctx); err != nil || c.LatestVersion != "2.1.0" {
		t.Errorf("stored policy: %+v %v", c, err)
	}
}

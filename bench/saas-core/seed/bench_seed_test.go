package e2e

// Overlaid onto saas-core's tests/e2e package by bench/saas-core/run.sh (go test -overlay), so the
// saas-core repository is not modified. It reuses the suite's own seeders and token minting, so
// the fixtures are exactly what the e2e suite would create.
//
// It runs only when BENCH_FIXTURES names the output file; otherwise it skips.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

func benchInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func TestBenchSeed(t *testing.T) {
	out := os.Getenv("BENCH_FIXTURES")
	if out == "" {
		t.Skip("BENCH_FIXTURES is not set")
	}
	cfg := LoadConfig()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, err := ConnectStagingDB(ctx, cfg.MongoURI)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	tenants, customers := benchInt("BENCH_TENANTS", 20), benchInt("BENCH_CUSTOMERS_PER_TENANT", 10)
	run := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	// Downtown Cairo, as in the e2e suite, with a small spread so the geo queries have work to do.
	const lat, lon = 30.0444, 31.2357

	tokens := map[string][]string{"user": nil, "owner": nil, "employee": nil}
	// Customer tokens per tenant. They are interleaved at the end so that consecutive tokens belong
	// to different tenants: the notification stream allows 5 open streams per tenant, and a scenario
	// that takes the first N tokens would otherwise ask one tenant for all of them.
	var perTenant [][]string
	var tenantIDs, userIDs []string
	for i := 0; i < tenants; i++ {
		tenant := fmt.Sprintf("bench-t%d-%s", i, run)
		owner, service := tenant, fmt.Sprintf("bench-svc%d-%s", i, run)
		dLat, dLon := lat+float64(i%5)*0.002, lon+float64(i%7)*0.002
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.SeedTenantAndService(ctx, tenant, owner, service, 25, 3, dLat, dLon))
		must(db.SeedWallet(ctx, tenant, 100000))
		must(db.SeedFreeSubscription(ctx, tenant))
		tenantIDs = append(tenantIDs, tenant)
		userIDs = append(userIDs, owner)

		tok, err := cfg.GenerateJWT(owner, "owner", tenant, owner+"@bench.local")
		must(err)
		tokens["owner"] = append(tokens["owner"], tok)

		for c := 0; c < 2; c++ {
			id := fmt.Sprintf("bench-courier%d-%d-%s", i, c, run)
			must(db.SeedCourier(ctx, tenant, id, id+"@bench.local", dLat+0.001, dLon+0.001))
			tok, err := cfg.GenerateJWT(id, "employee", tenant, id+"@bench.local")
			must(err)
			tokens["employee"] = append(tokens["employee"], tok)
			userIDs = append(userIDs, id)
		}
		perTenant = append(perTenant, nil)
		for c := 0; c < customers; c++ {
			id := fmt.Sprintf("bench-cust%d-%d-%s", i, c, run)
			must(db.SeedCustomer(ctx, tenant, id, id+"@bench.local"))
			tok, err := cfg.GenerateJWT(id, "user", tenant, id+"@bench.local")
			must(err)
			perTenant[i] = append(perTenant[i], tok)
			userIDs = append(userIDs, id)
		}
	}

	for c := 0; c < customers; c++ {
		for i := range perTenant {
			tokens["user"] = append(tokens["user"], perTenant[i][c])
		}
	}

	fx := map[string]any{
		"base_url": cfg.GatewayURL,
		"tokens":   tokens,
		"vars":     map[string]string{"lat": fmt.Sprint(lat), "lon": fmt.Sprint(lon)},
		// Used by the cleanup step; never sent to the stack.
		"seeded": map[string]any{"tenants": tenantIDs, "users": userIDs},
	}
	b, _ := json.MarshalIndent(fx, "", "  ")
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d tenants, %d users; fixtures in %s", len(tenantIDs), len(userIDs), out)
}

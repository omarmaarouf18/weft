package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

// newOrders starts the service with in-memory orders and returns its server, a
// way to mint tokens for a user of a tenant, and a request helper.
func newOrders(t *testing.T) (*service.Service, *httptest.Server, func(user, tenant string) string, func(method, path, token string, body any, hdr map[string]string) (*http.Response, map[string]any)) {
	t.Helper()
	tk := testutil.NewTokens(t)
	env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
	s, err := service.New("orders", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()), service.BehindGateway())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	token := func(user, tenant string) string {
		tok, err := tk.Issue(jwt.Subject{UserID: user, TenantID: tenant})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	do := func(method, path, token string, body any, hdr map[string]string) (*http.Response, map[string]any) {
		var b bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&b).Encode(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, &b)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	return s, srv, token, do
}

func TestOrdersEndToEnd(t *testing.T) {
	s, srv, token, do := newOrders(t)
	alice, bob := token("alice", "acme"), token("bob", "acme")

	resp, order := do("POST", "/orders", alice, map[string]string{"item": "book"}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, order)
	}
	id := order["id"].(string)

	if resp, _ := do("GET", "/orders/"+id, alice, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("owner get: %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/orders/"+id, bob, nil, nil); resp.StatusCode != 404 {
		t.Fatalf("other user must get 404, got %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/orders/"+id, "", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/orders/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+alice)
	// In dev (APP_ENV=test) there is no TLS, so a direct call is allowed;
	// outside dev BehindGateway requires the gateway's certificate (see
	// kit/service TestServiceIdentityFromCertificates).
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 200 {
		t.Fatalf("direct call in dev: %d, want 200", r.StatusCode)
	}
	if resp, _ := do("GET", "/internal/orders/"+id+"?tenant_id=acme", "", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("internal get: %d", resp.StatusCode)
	}

	// users.deleted removes the user's orders.
	if _, err := s.Publish(context.Background(), "users.deleted", UserDeleted{UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if resp, _ := do("GET", "/orders/"+id, alice, nil, nil); resp.StatusCode == 404 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("order still present after users.deleted")
}

// TestTenantIsolation proves the pattern in docs/SECURITY.md ("Tenant
// isolation"): whatever a caller sends, an order is only ever read inside the
// tenant of the caller's token, and a token without a tenant is a tenant of
// its own, never "all of them".
func TestTenantIsolation(t *testing.T) {
	_, _, token, do := newOrders(t)
	acme, globex := token("alice", "acme"), token("alice", "globex") // the same user id in two tenants
	other := token("mallory", "globex")
	noTenant := token("alice", "")

	resp, order := do("POST", "/orders", acme, map[string]string{"item": "book"}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, order)
	}
	id := order["id"].(string)
	if order["tenant_id"] != "acme" {
		t.Fatalf("the order carries tenant %v, want the token's tenant acme", order["tenant_id"])
	}

	// A tenant id in the body or the query never moves an order to another
	// tenant: it is ignored, and the stored tenant is the token's.
	resp, spoofed := do("POST", "/orders?tenant_id=globex", acme, map[string]string{"item": "pen", "tenant_id": "globex"}, nil)
	if resp.StatusCode != 201 || spoofed["tenant_id"] != "acme" {
		t.Fatalf("spoofed tenant: %d %v, want 201 in tenant acme", resp.StatusCode, spoofed)
	}

	if resp, _ := do("GET", "/orders/"+id, acme, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("own tenant: %d, want 200", resp.StatusCode)
	}
	// Another tenant: even the same user id, and even asking with the
	// victim's tenant in the query, gets 404.
	for name, tok := range map[string]string{"same user id, other tenant": globex, "other user, other tenant": other} {
		if resp, _ := do("GET", "/orders/"+id+"?tenant_id=acme", tok, nil, nil); resp.StatusCode != 404 {
			t.Fatalf("%s: %d, want 404", name, resp.StatusCode)
		}
	}
	// A token without a tenant is its own (empty) tenant: it cannot read
	// acme's order, and what it creates is invisible to acme.
	if resp, _ := do("GET", "/orders/"+id, noTenant, nil, nil); resp.StatusCode != 404 {
		t.Fatalf("token without tenant reads acme's order: %d, want 404", resp.StatusCode)
	}
	resp, mine := do("POST", "/orders", noTenant, map[string]string{"item": "x"}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("create without tenant: %d, want 201", resp.StatusCode)
	}
	if resp, _ := do("GET", "/orders/"+mine["id"].(string), acme, nil, nil); resp.StatusCode != 404 {
		t.Fatalf("acme reads an order stored without a tenant: %d, want 404", resp.StatusCode)
	}

	// The internal route applies the tenant it is given the same way; none
	// given means the empty tenant, not "any".
	if resp, _ := do("GET", "/internal/orders/"+id, "", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("internal without tenant: %d, want 404", resp.StatusCode)
	}
	if resp, _ := do("GET", "/internal/orders/"+id+"?tenant_id=globex", "", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("internal, wrong tenant: %d, want 404", resp.StatusCode)
	}
	if resp, _ := do("GET", "/internal/orders/"+id+"?tenant_id=acme", "", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("internal, right tenant: %d, want 200", resp.StatusCode)
	}
}

func TestListOrders(t *testing.T) {
	_, srv, token, do := newOrders(t)
	aliceAcme := token("alice", "acme")
	bobAcme := token("bob", "acme")
	aliceGlobex := token("alice", "globex")

	getPage := func(path, tok string) (*http.Response, httpx.PageResult[Order], string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var page httpx.PageResult[Order]
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatalf("unmarshal %q: %v", string(raw), err)
			}
		}
		return resp, page, string(raw)
	}

	// No token is refused.
	if resp, _, _ := getPage("/orders", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous list: %d, want 401", resp.StatusCode)
	}

	// Seed 5 orders for alice in acme (strictly increasing timestamps so
	// newest-first order is deterministic), plus orders for another user in
	// the same tenant and the same user in another tenant.
	var wantIDs []string
	for i := 1; i <= 5; i++ {
		if i > 1 {
			time.Sleep(time.Millisecond)
		}
		resp, order := do("POST", "/orders", aliceAcme, map[string]string{"item": fmt.Sprintf("item-%d", i)}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create alice order %d: %d %v", i, resp.StatusCode, order)
		}
		wantIDs = append(wantIDs, order["id"].(string))
	}
	for i := 1; i <= 2; i++ {
		if resp, order := do("POST", "/orders", bobAcme, map[string]string{"item": fmt.Sprintf("bob-%d", i)}, nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("create bob order %d: %d %v", i, resp.StatusCode, order)
		}
	}
	for i := 1; i <= 3; i++ {
		if resp, order := do("POST", "/orders", aliceGlobex, map[string]string{"item": fmt.Sprintf("globex-%d", i)}, nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("create globex order %d: %d %v", i, resp.StatusCode, order)
		}
	}

	// Default page (1) and limit (20): returns only alice's acme orders,
	// newest first; another user's and another tenant's orders are neither
	// listed nor counted.
	resp, page, _ := getPage("/orders", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("default list: %d, want 200", resp.StatusCode)
	}
	if page.Page != 1 || page.Limit != 20 || page.Total != 5 || page.HasNext {
		t.Fatalf("default page = %+v, want page=1 limit=20 total=5 has_next=false", page)
	}
	if len(page.Items) != 5 {
		t.Fatalf("default items len = %d, want 5", len(page.Items))
	}
	for i, o := range page.Items {
		wantID := wantIDs[len(wantIDs)-1-i]
		if o.ID != wantID {
			t.Fatalf("item[%d].ID = %q, want %q (newest first)", i, o.ID, wantID)
		}
		if o.TenantID != "acme" || o.UserID != "alice" {
			t.Fatalf("item[%d] leaked order %+v", i, o)
		}
	}

	// Second page with has_next true (5 items, limit 2 -> page 2 holds items 3..4, 1 left).
	resp, page, _ = getPage("/orders?page=2&limit=2", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page 2 (limit 2): %d, want 200", resp.StatusCode)
	}
	if page.Page != 2 || page.Limit != 2 || page.Total != 5 || !page.HasNext {
		t.Fatalf("page 2 (limit 2) = %+v, want page=2 limit=2 total=5 has_next=true", page)
	}
	if len(page.Items) != 2 || page.Items[0].ID != wantIDs[2] || page.Items[1].ID != wantIDs[1] {
		t.Fatalf("page 2 (limit 2) items = %+v, want [%s %s]", page.Items, wantIDs[2], wantIDs[1])
	}

	// Final page (page 3 with limit 2) and a second page reaching the end
	// (page 2 with limit 3) both have has_next false.
	resp, page, _ = getPage("/orders?page=3&limit=2", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page 3 (limit 2): %d, want 200", resp.StatusCode)
	}
	if page.Page != 3 || page.Limit != 2 || page.Total != 5 || page.HasNext {
		t.Fatalf("page 3 (limit 2) = %+v, want page=3 limit=2 total=5 has_next=false", page)
	}
	if len(page.Items) != 1 || page.Items[0].ID != wantIDs[0] {
		t.Fatalf("page 3 (limit 2) items = %+v, want [%s]", page.Items, wantIDs[0])
	}

	resp, page, _ = getPage("/orders?page=2&limit=3", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page 2 (limit 3): %d, want 200", resp.StatusCode)
	}
	if page.Page != 2 || page.Limit != 3 || page.Total != 5 || page.HasNext {
		t.Fatalf("page 2 (limit 3) = %+v, want page=2 limit=3 total=5 has_next=false", page)
	}
	if len(page.Items) != 2 || page.Items[0].ID != wantIDs[1] || page.Items[1].ID != wantIDs[0] {
		t.Fatalf("page 2 (limit 3) items = %+v, want [%s %s]", page.Items, wantIDs[1], wantIDs[0])
	}

	// Empty page past the end encodes items as [], never null.
	resp, page, raw := getPage("/orders?page=10&limit=2", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("past end: %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(raw, `"items":[]`) {
		t.Fatalf("past end body = %q, want empty items array", raw)
	}
	if page.Page != 10 || page.Limit != 2 || page.Total != 5 || page.HasNext || len(page.Items) != 0 {
		t.Fatalf("past end = %+v, want page=10 limit=2 total=5 has_next=false empty items", page)
	}

	// Limit above 100 falls back to the default (20).
	resp, page, _ = getPage("/orders?limit=101", aliceAcme)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("limit above max: %d, want 200", resp.StatusCode)
	}
	if page.Page != 1 || page.Limit != 20 || page.Total != 5 || page.HasNext || len(page.Items) != 5 {
		t.Fatalf("limit=101 = %+v, want page=1 limit=20 total=5 has_next=false 5 items", page)
	}

	// Another user and another tenant each see only their own orders and counts.
	resp, page, _ = getPage("/orders", bobAcme)
	if resp.StatusCode != http.StatusOK || page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("bob list: status=%d page=%+v, want 200 with total=2 and 2 items", resp.StatusCode, page)
	}
	for _, o := range page.Items {
		if o.TenantID != "acme" || o.UserID != "bob" {
			t.Fatalf("bob list leaked order %+v", o)
		}
	}
	resp, page, _ = getPage("/orders", aliceGlobex)
	if resp.StatusCode != http.StatusOK || page.Total != 3 || len(page.Items) != 3 {
		t.Fatalf("alice globex list: status=%d page=%+v, want 200 with total=3 and 3 items", resp.StatusCode, page)
	}
	for _, o := range page.Items {
		if o.TenantID != "globex" || o.UserID != "alice" {
			t.Fatalf("alice globex list leaked order %+v", o)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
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

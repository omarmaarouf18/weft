package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

func TestOrdersEndToEnd(t *testing.T) {
	tk := testutil.NewTokens(t)
	env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
	s, err := service.New("orders", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()), service.BehindGateway())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	alice, bob := tk.Token(t, "alice"), tk.Token(t, "bob")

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
	if resp, _ := do("GET", "/internal/orders/"+id, "", nil, nil); resp.StatusCode != 200 {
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

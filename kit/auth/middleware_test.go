package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
)

func ok(w http.ResponseWriter, r *http.Request) {
	if c := ClaimsFrom(r.Context()); c != nil {
		w.Header().Set("X-User", c.UserID)
	}
	w.WriteHeader(200)
}

func do(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestRequireUser(t *testing.T) {
	keys, err := jwt.GenerateSigningKey("test")
	if err != nil {
		t.Fatal(err)
	}
	sk, err := jwt.NewSigningKeys(keys)
	if err != nil {
		t.Fatal(err)
	}
	m, err := jwt.New(jwt.Options{Keys: sk, Dev: true})
	if err != nil {
		t.Fatal(err)
	}
	user, _ := m.Issue(jwt.Subject{UserID: "u1", Role: "student"})
	admin, _ := m.Issue(jwt.Subject{UserID: "u2", Role: "admin"})

	h := RequireUser(m, UserOptions{})(http.HandlerFunc(ok))
	if do(h, "/", nil).Code != 401 {
		t.Fatal("no token must be 401")
	}
	w := do(h, "/", map[string]string{"Authorization": "Bearer " + user})
	if w.Code != 200 || w.Header().Get("X-User") != "u1" {
		t.Fatalf("valid token: %d %v", w.Code, w.Header())
	}
	if do(h, "/?token="+user, nil).Code != 401 {
		t.Fatal("query token must be refused unless allowed")
	}
	q := RequireUser(m, UserOptions{AllowQueryToken: true})(http.HandlerFunc(ok))
	if do(q, "/?token="+user, nil).Code != 200 {
		t.Fatal("query token when allowed")
	}
	roles := RequireUser(m, UserOptions{Roles: []string{"admin"}})(http.HandlerFunc(ok))
	if do(roles, "/", map[string]string{"Authorization": "Bearer " + user}).Code != 403 {
		t.Fatal("wrong role must be 403")
	}
	if do(roles, "/", map[string]string{"Authorization": "Bearer " + admin}).Code != 200 {
		t.Fatal("right role must pass")
	}
}

func TestFromGatewayWithoutCertificates(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	dev := FromGateway(GatewayOptions{Skip: []string{"/internal/"}})(ok)
	if do(dev, "/x", nil).Code != 200 {
		t.Fatal("dev direct calls are allowed")
	}
	if do(dev, "/internal/y", nil).Code != 200 {
		t.Fatal("skipped prefixes pass")
	}
	prod := FromGateway(GatewayOptions{RequireCertificate: true})(ok)
	if do(prod, "/x", nil).Code != 401 {
		t.Fatal("outside dev a certificate is required")
	}
}

package auth_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
)

func ExampleRequireUser() {
	key, err := jwt.GenerateSigningKey("k1")
	if err != nil {
		panic(err)
	}
	keys, err := jwt.NewSigningKeys(key)
	if err != nil {
		panic(err)
	}
	tokens, err := jwt.New(jwt.Options{Keys: keys, Dev: true})
	if err != nil {
		panic(err)
	}

	handler := auth.RequireUser(tokens, auth.UserOptions{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := auth.ClaimsFrom(r.Context())
		_, _ = fmt.Fprintf(w, "user=%s tenant=%s", c.UserID, c.TenantID)
	}))

	// Without a token, the middleware answers 401.
	anon := httptest.NewRecorder()
	handler.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/orders", nil))
	fmt.Println(anon.Code)

	// With a valid bearer token, claims are available through ClaimsFrom.
	tok, err := tokens.Issue(jwt.Subject{UserID: "alice", TenantID: "acme"})
	if err != nil {
		panic(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/orders", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Body.String())
	// Output:
	// 401
	// 200 user=alice tenant=acme
}

func ExampleRequireUser_roles() {
	key, err := jwt.GenerateSigningKey("k1")
	if err != nil {
		panic(err)
	}
	keys, err := jwt.NewSigningKeys(key)
	if err != nil {
		panic(err)
	}
	tokens, err := jwt.New(jwt.Options{Keys: keys, Dev: true})
	if err != nil {
		panic(err)
	}

	adminOnly := auth.RequireUser(tokens, auth.UserOptions{Roles: []string{"admin"}})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	)

	memberTok, err := tokens.Issue(jwt.Subject{UserID: "alice", Role: "member"})
	if err != nil {
		panic(err)
	}
	adminTok, err := tokens.Issue(jwt.Subject{UserID: "bob", Role: "admin"})
	if err != nil {
		panic(err)
	}

	for _, tok := range []string{memberTok, adminTok} {
		req := httptest.NewRequest(http.MethodGet, "/admin/reports", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		adminOnly.ServeHTTP(rec, req)
		fmt.Println(rec.Code)
	}
	// Output:
	// 403
	// 200
}

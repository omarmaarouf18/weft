package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/services/internal/openapi"
)

// coveredElsewhere lists documented responses that need a production
// certificate setup this harness (APP_ENV=test, plain HTTP) cannot produce.
var coveredElsewhere = map[string]string{}

func init() {
	why401 := "kit/auth TestServicesOnlyFailsClosedByDefault: no certificate is refused with 401 unless AllowWithoutCertificate (dev)"
	why403 := "kit/auth TestServicesOnlyFailsClosedByDefault: a certificate name outside the allow list (or the gateway) gets 403"
	for _, op := range []string{"GET /internal/jwks", "GET /internal/users/{id}", "POST /internal/users/{id}/revoke", "POST /internal/users/{id}/role"} {
		coveredElsewhere[op+" 401"] = why401
		coveredElsewhere[op+" 403"] = why403
	}
}

func keyList(m map[string]any) []string {
	k := make([]string, 0, len(m))
	for name := range m {
		k = append(k, name)
	}
	sort.Strings(k)
	return k
}

func fieldsOf(t *testing.T, what string, m map[string]any, required, optional []string) {
	t.Helper()
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
		if _, ok := m[k]; !ok {
			t.Errorf("%s: missing field %q in %v", what, k, keyList(m))
		}
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			t.Errorf("%s: undocumented field %q (the contract lists %v + optional %v)", what, k, required, optional)
		}
	}
}

// TestOpenAPIContract drives every operation and status code that openapi.yaml
// documents against the real handlers, checks the shape of each body, and
// fails when the spec lists something the code does not do or the code answers
// with something the spec does not list.
func TestOpenAPIContract(t *testing.T) {
	spec, err := openapi.Operations("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for _, op := range spec {
		for _, st := range op.Statuses {
			documented[op.Key()+" "+st] = true
		}
	}
	observed := map[string]bool{}

	h := newHarness(t)
	call := func(method, template, path, token string, body any) (int, http.Header, map[string]any, []byte) {
		t.Helper()
		var rdr io.Reader
		if s, ok := body.(string); ok {
			rdr = strings.NewReader(s)
		} else if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, h.srv.URL+path, rdr)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		observed[method+" "+template+" "+strconv.Itoa(resp.StatusCode)] = true
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, resp.Header, out, raw
	}
	errBody := func(what string, m map[string]any, code string, withRequestID bool) {
		t.Helper()
		req := []string{"error", "code"}
		if withRequestID {
			req = append(req, "request_id")
		}
		fieldsOf(t, what, m, req, nil)
		if m["code"] != code {
			t.Errorf("%s: code = %v, want %q", what, m["code"], code)
		}
	}
	otp := func(channel, dest string) (int, http.Header, map[string]any) {
		st, hd, b, _ := call("POST", "/auth/otp/request", "/auth/otp/request", "", map[string]string{"channel": channel, "destination": dest})
		return st, hd, b
	}
	verify := func(channel, dest, code string) (int, http.Header, map[string]any) {
		st, hd, b, _ := call("POST", "/auth/otp/verify", "/auth/otp/verify", "", map[string]string{"channel": channel, "destination": dest, "code": code, "client": "contract-test"})
		return st, hd, b
	}
	userFields := func(what string, u map[string]any, optional ...string) {
		fieldsOf(t, what, u, []string{"id", "role", "created_at"}, append([]string{"email", "phone"}, optional...))
		if _, err := time.Parse(time.RFC3339Nano, u["created_at"].(string)); err != nil {
			t.Errorf("%s: created_at is not RFC 3339: %v", what, u["created_at"])
		}
	}

	// POST /auth/otp/request: 202, then the sign-in with the code.
	st, _, b := otp("email", " Alice@Example.com ")
	if st != 202 {
		t.Fatalf("otp request: %d %v", st, b)
	}
	fieldsOf(t, "202 body", b, []string{"status", "expires_in"}, nil)
	if b["status"] != "sent" || b["expires_in"].(float64) != 300 {
		t.Errorf("202 body = %v, want status sent and expires_in 300", b)
	}
	code := h.cap.code(t, "alice@example.com")
	for name, in := range map[string]any{
		"not JSON": "nope", "unknown channel": map[string]string{"channel": "fax", "destination": "x"},
		"bad email": map[string]string{"channel": "email", "destination": "not-an-email"},
		"bad phone": map[string]string{"channel": "phone", "destination": "0100"},
	} {
		st, _, e, _ := call("POST", "/auth/otp/request", "/auth/otp/request", "", in)
		if st != 400 {
			t.Fatalf("%s: %d, want 400", name, st)
		}
		errBody("400 "+name, e, "invalid_request", false)
	}

	// POST /auth/otp/verify: 200 with tokens; the code works once; wrong codes 401; 400.
	st, _, tok := verify("email", "alice@example.com", " "+code+" ")
	if st != 200 {
		t.Fatalf("verify: %d %v", st, tok)
	}
	fieldsOf(t, "200 TokenResponse (verify)", tok, []string{"access_token", "refresh_token", "token_type", "expires_in", "user"}, []string{"new_user"})
	if tok["token_type"] != "Bearer" || tok["expires_in"].(float64) != 900 || tok["new_user"] != true {
		t.Errorf("token response = %v, want Bearer, 900 s and new_user true on the first sign-in", tok)
	}
	user := tok["user"].(map[string]any)
	userFields("TokenResponse.user", user)
	if user["email"] != "alice@example.com" || user["role"] != "user" {
		t.Errorf("user = %v", user)
	}
	if _, has := user["phone"]; has {
		t.Errorf("phone must be omitted for an email user: %v", user)
	}
	access, refresh, uid := tok["access_token"].(string), tok["refresh_token"].(string), user["id"].(string)
	st, _, e := verify("email", "alice@example.com", code)
	if st != 401 {
		t.Fatalf("replayed code: %d, want 401", st)
	}
	errBody("401 invalid_code", e, "invalid_code", false)
	if st, _, e, _ := call("POST", "/auth/otp/verify", "/auth/otp/verify", "", "nope"); st != 400 {
		t.Fatalf("verify with a bad body: %d", st)
	} else {
		errBody("400 verify", e, "invalid_request", false)
	}
	// A second sign-in is not a new user.
	otp("email", "alice@example.com")
	if _, _, again := verify("email", "alice@example.com", h.cap.code(t, "alice@example.com")); again["new_user"] != nil {
		t.Errorf("a returning user must not carry new_user: %v", again["new_user"])
	}
	// A phone sign-up has a phone and no email.
	otp("phone", "+201001234567")
	_, _, ph := verify("phone", "+20 100-123 4567", h.cap.code(t, "+201001234567"))
	pu, _ := ph["user"].(map[string]any)
	userFields("phone user", pu)
	if pu["phone"] != "+201001234567" {
		t.Errorf("phone user = %v", pu)
	}
	if _, has := pu["email"]; has {
		t.Errorf("email must be omitted for a phone user: %v", pu)
	}

	// Lockout: five wrong codes lock verification, even for the right code.
	otp("email", "mallory@example.com")
	real := h.cap.code(t, "mallory@example.com")
	for i := 0; i < 5; i++ {
		verify("email", "mallory@example.com", "000000x")
	}
	st, hd, e := verify("email", "mallory@example.com", real)
	if st != 429 {
		t.Fatalf("after 5 wrong codes: %d, want 429", st)
	}
	errBody("429 locked", e, "locked", false)
	if secs, err := strconv.Atoi(hd.Get("Retry-After")); err != nil || secs < 1 {
		t.Errorf("Retry-After = %q, want whole seconds", hd.Get("Retry-After"))
	}
	// Rate limit: the sixth request for one destination in 15 minutes.
	var limited bool
	for i := 0; i < 7 && !limited; i++ {
		st, hd, e = otp("email", "flood@example.com")
		limited = st == 429
	}
	if !limited {
		t.Fatal("the per-destination limit never applied")
	}
	errBody("429 rate_limited", e, "rate_limited", false)
	if secs, err := strconv.Atoi(hd.Get("Retry-After")); err != nil || secs < 1 {
		t.Errorf("Retry-After = %q, want whole seconds", hd.Get("Retry-After"))
	}

	// GET /auth/me: 200 with the user; 401 without and with a bad token; 404 for a ghost.
	st, _, me, _ := call("GET", "/auth/me", "/auth/me", access, nil)
	if st != 200 || me["id"] != uid {
		t.Fatalf("me: %d %v", st, me)
	}
	userFields("200 /auth/me", me)
	st, _, e, _ = call("GET", "/auth/me", "/auth/me", "", nil)
	if st != 401 {
		t.Fatalf("me without a token: %d", st)
	}
	errBody("401 without a token", e, "unauthorized", true)
	st, _, e, _ = call("GET", "/auth/me", "/auth/me", "not.a.token", nil)
	if st != 401 {
		t.Fatalf("me with a bad token: %d", st)
	}
	errBody("401 with a bad token", e, "invalid_token", true)
	ghost, err := h.a.jwt.Issue(jwt.Subject{UserID: "ghost", Role: "user", SID: "ghost-sid"})
	if err != nil {
		t.Fatal(err)
	}
	st, _, e, _ = call("GET", "/auth/me", "/auth/me", ghost, nil)
	if st != 404 {
		t.Fatalf("me for a user that does not exist: %d, want 404", st)
	}
	fieldsOf(t, "404 body", e, []string{"error"}, nil)

	// POST /auth/refresh: rotation, reuse detection, 400, 401.
	st, _, ref, _ := call("POST", "/auth/refresh", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	if st != 200 {
		t.Fatalf("refresh: %d %v", st, ref)
	}
	fieldsOf(t, "200 TokenResponse (refresh)", ref, []string{"access_token", "refresh_token", "token_type", "expires_in", "user"}, nil)
	if ref["refresh_token"] == refresh {
		t.Error("the refresh token must rotate")
	}
	st, _, e, _ = call("POST", "/auth/refresh", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	if st != 401 {
		t.Fatalf("a used refresh token: %d, want 401", st)
	}
	errBody("401 refresh", e, "invalid_token", false)
	if st, _, _, _ := call("GET", "/auth/me", "/auth/me", ref["access_token"].(string), nil); st != 401 {
		t.Errorf("reuse of a refresh token must revoke the whole session; the new access token answers %d", st)
	}
	for _, in := range []any{"nope", map[string]string{}, map[string]string{"refresh_token": ""}} {
		st, _, e, _ := call("POST", "/auth/refresh", "/auth/refresh", "", in)
		if st != 400 {
			t.Fatalf("refresh with %v: %d, want 400", in, st)
		}
		errBody("400 refresh", e, "invalid_request", false)
	}

	// POST /auth/logout: 204, the session ends; 401 without a token.
	otp("email", "alice@example.com")
	_, _, again := verify("email", "alice@example.com", h.cap.code(t, "alice@example.com"))
	a2, r2 := again["access_token"].(string), again["refresh_token"].(string)
	if st, _, _, _ := call("POST", "/auth/logout", "/auth/logout", "", nil); st != 401 {
		t.Fatalf("logout without a token: %d", st)
	}
	if st, _, _, _ := call("POST", "/auth/logout", "/auth/logout", a2, map[string]string{"refresh_token": r2}); st != 204 {
		t.Fatalf("logout: %d", st)
	}
	if st, _, _, _ := call("GET", "/auth/me", "/auth/me", a2, nil); st != 401 {
		t.Errorf("access token after logout: %d, want 401", st)
	}
	if st, _, _, _ := call("POST", "/auth/refresh", "/auth/refresh", "", map[string]string{"refresh_token": r2}); st != 401 {
		t.Errorf("refresh token after logout: %d, want 401", st)
	}
	// logout without a body is fine too.
	otp("email", "alice@example.com")
	_, _, third := verify("email", "alice@example.com", h.cap.code(t, "alice@example.com"))
	if st, _, _, _ := call("POST", "/auth/logout", "/auth/logout", third["access_token"].(string), nil); st != 204 {
		t.Errorf("logout without a body: %d, want 204", st)
	}

	// JWKS, public and internal: the same key set, and it verifies the tokens.
	for _, route := range []string{"/auth/.well-known/jwks.json", "/internal/jwks"} {
		st, hd, set, _ := call("GET", route, route, "", nil)
		if st != 200 {
			t.Fatalf("%s: %d", route, st)
		}
		if hd.Get("Content-Type") != "application/jwk-set+json" || hd.Get("Cache-Control") != "public, max-age=300" {
			t.Errorf("%s headers: %v", route, hd)
		}
		fieldsOf(t, route, set, []string{"keys"}, nil)
		keys := set["keys"].([]any)
		if len(keys) == 0 {
			t.Fatalf("%s: no keys", route)
		}
		jwk := keys[0].(map[string]any)
		fieldsOf(t, route+" key", jwk, []string{"kty", "crv", "x", "kid", "alg", "use"}, nil)
		if jwk["kty"] != "OKP" || jwk["crv"] != "Ed25519" || jwk["alg"] != "EdDSA" || jwk["use"] != "sig" {
			t.Errorf("%s key = %v", route, jwk)
		}
		if x, err := base64.RawURLEncoding.DecodeString(jwk["x"].(string)); err != nil || len(x) != 32 {
			t.Errorf("%s: x is not a base64url Ed25519 key: %v", route, jwk["x"])
		}
		hdr, _, _ := strings.Cut(access, ".")
		raw, _ := base64.RawURLEncoding.DecodeString(hdr)
		var th map[string]any
		_ = json.Unmarshal(raw, &th)
		if th["alg"] != "EdDSA" || th["kid"] != jwk["kid"] {
			t.Errorf("access token header %v does not match the published key %v", th, jwk["kid"])
		}
	}

	// Internal routes (no certificate is needed in dev).
	st, _, u, _ := call("GET", "/internal/users/{id}", "/internal/users/"+uid, "", nil)
	if st != 200 || u["id"] != uid {
		t.Fatalf("internal user: %d %v", st, u)
	}
	userFields("200 /internal/users/{id}", u)
	st, _, e, _ = call("GET", "/internal/users/{id}", "/internal/users/nobody", "", nil)
	if st != 404 {
		t.Fatalf("internal user that does not exist: %d", st)
	}
	fieldsOf(t, "404 internal user", e, []string{"error"}, nil)

	// Role: 204 signs the user out; 400; 404.
	otp("email", "bob@example.com")
	_, _, bobTok := verify("email", "bob@example.com", h.cap.code(t, "bob@example.com"))
	bob, bobAccess := bobTok["user"].(map[string]any)["id"].(string), bobTok["access_token"].(string)
	for _, in := range []any{"nope", map[string]string{}, map[string]string{"role": strings.Repeat("r", 33)}} {
		st, _, e, _ := call("POST", "/internal/users/{id}/role", "/internal/users/"+bob+"/role", "", in)
		if st != 400 {
			t.Fatalf("role with %v: %d, want 400", in, st)
		}
		errBody("400 role", e, "invalid_request", false)
	}
	if st, _, e, _ := call("POST", "/internal/users/{id}/role", "/internal/users/nobody/role", "", map[string]string{"role": "admin"}); st != 404 {
		t.Fatalf("role for a user that does not exist: %d", st)
	} else {
		fieldsOf(t, "404 role", e, []string{"error"}, nil)
	}
	if st, _, _, _ := call("POST", "/internal/users/{id}/role", "/internal/users/"+bob+"/role", "", map[string]string{"role": "admin"}); st != 204 {
		t.Fatalf("role: %d", st)
	}
	if st, _, _, _ := call("GET", "/auth/me", "/auth/me", bobAccess, nil); st != 401 {
		t.Errorf("a role change must sign the user out; the old token answers %d", st)
	}
	_, _, bobNow, _ := call("GET", "/internal/users/{id}", "/internal/users/"+bob, "", nil)
	if bobNow["role"] != "admin" {
		t.Errorf("role after the change = %v", bobNow["role"])
	}

	// Revoke: 204 signs a user out everywhere, for any id.
	otp("email", "carol@example.com")
	_, _, carolTok := verify("email", "carol@example.com", h.cap.code(t, "carol@example.com"))
	carol, carolAccess, carolRefresh := carolTok["user"].(map[string]any)["id"].(string), carolTok["access_token"].(string), carolTok["refresh_token"].(string)
	if st, _, _, _ := call("POST", "/internal/users/{id}/revoke", "/internal/users/"+carol+"/revoke", "", nil); st != 204 {
		t.Fatalf("revoke: %d", st)
	}
	if st, _, _, _ := call("GET", "/auth/me", "/auth/me", carolAccess, nil); st != 401 {
		t.Errorf("access token after revoke: %d, want 401", st)
	}
	if st, _, _, _ := call("POST", "/auth/refresh", "/auth/refresh", "", map[string]string{"refresh_token": carolRefresh}); st != 401 {
		t.Errorf("refresh token after revoke: %d, want 401", st)
	}
	if st, _, _, _ := call("POST", "/internal/users/{id}/revoke", "/internal/users/nobody/revoke", "", nil); st != 204 {
		t.Errorf("revoke of an unknown id: %d, want 204", st)
	}

	// Every documented response was exercised, and nothing undocumented was seen.
	for key := range documented {
		if !observed[key] {
			if why, ok := coveredElsewhere[key]; ok {
				t.Logf("%s: covered by %s", key, why)
				continue
			}
			t.Errorf("openapi.yaml documents %q but no step of this test produced it", key)
		}
	}
	for key := range observed {
		if !documented[key] {
			t.Errorf("the service answered %q, which openapi.yaml does not document", key)
		}
	}
	for key := range coveredElsewhere {
		if !documented[key] {
			t.Errorf("coveredElsewhere names %q, which openapi.yaml does not document", key)
		}
	}
}

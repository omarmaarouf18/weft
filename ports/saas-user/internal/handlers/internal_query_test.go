package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #31: both auth-service lookups must carry the ID as one id value. In
// GET /auth/user, user_id wins over id, so an unescaped "&user_id=" would look
// up another user.
func TestVerifyEmployeeAssignment_IDsAreOneQueryValue(t *testing.T) {
	const employeeID = "emp-1&user_id=emp-2"
	const ownerID = "owner+1#x"

	var queries []map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		role := "employee"
		if len(queries) == 2 {
			role = "owner"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"role": role, "tenant_id": ownerID, "is_active": true})
	}))
	defer srv.Close()

	u := &UserService{
		authServiceURL: srv.URL,
		authClient:     newPeerClient(peerOrNil("auth-service", srv.URL), ""),
	}
	if ok, err := u.verifyEmployeeAssignment(employeeID, ownerID); err != nil || !ok {
		t.Fatalf("got ok=%v err=%v, want true", ok, err)
	}

	want := []string{employeeID, ownerID}
	if len(queries) != len(want) {
		t.Fatalf("got %d auth-service calls, want %d", len(queries), len(want))
	}
	for i, id := range want {
		if q := queries[i]; len(q) != 1 || len(q["id"]) != 1 || q["id"][0] != id {
			t.Errorf("call %d: ID %q reached auth-service as %v", i+1, id, q)
		}
	}
}

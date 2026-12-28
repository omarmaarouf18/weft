package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

type auditLogPage struct {
	Count      int                         `json:"count"`
	Entries    []models.AuditEntryResponse `json:"entries"`
	HasMore    bool                        `json:"has_more"`
	NextCursor string                      `json:"next_cursor"`
}

func TestAuditLogLimit(t *testing.T) {
	for query, want := range map[string]int{
		"":                   auditLogUnpagedLimit,
		"page=1":             auditLogUnpagedLimit,
		"cursor=abc":         auditLogDefaultLimit,
		"limit=10":           10,
		"limit=10&cursor=ab": 10,
		"limit=0":            auditLogDefaultLimit,
		"limit=-5":           auditLogDefaultLimit,
		"limit=many":         auditLogDefaultLimit,
		"limit=200":          auditLogMaxLimit,
		"limit=100000":       auditLogMaxLimit,
	} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if got := auditLogLimit(q); got != want {
			t.Errorf("auditLogLimit(%q) = %d, want %d", query, got, want)
		}
	}
}

func TestGetAuditLog_Pagination(t *testing.T) {
	a, s, cleanup := setupTestAuth(t)
	if a == nil {
		t.Skip("setup failed")
		return
	}
	defer cleanup()

	ctx := context.Background()
	const tenant = "owner-paging"
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	add := func(id, tenantID string, at time.Time) {
		t.Helper()
		if err := s.AppendAudit(ctx, models.AuditEntry{ID: id, TenantID: tenantID, Action: "check_in", Timestamp: at}); err != nil {
			t.Fatalf("AppendAudit failed: %v", err)
		}
	}
	// e2, e3 and e4 share a timestamp, so page borders fall inside a tie.
	add("e1", tenant, base)
	add("e2", tenant, base.Add(time.Minute))
	add("e3", tenant, base.Add(time.Minute))
	add("e4", tenant, base.Add(time.Minute))
	add("e5", tenant, base.Add(2*time.Minute))
	add("other", "owner-other", base.Add(time.Minute))

	token, err := testToken(tenant, string(models.RoleOwner), tenant, "paging@example.com")
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	get := func(extra string, wantCode int) auditLogPage {
		t.Helper()
		req := httptest.NewRequest("GET", "/auth/audit-log?tenant_id="+tenant+extra, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		a.GetAuditLog(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("GET %q: expected %d, got %d: %s", extra, wantCode, rec.Code, rec.Body.String())
		}
		var page auditLogPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return page
	}
	ids := func(p auditLogPage) string {
		var out []string
		for _, e := range p.Entries {
			out = append(out, e.ID)
		}
		return fmt.Sprint(out)
	}

	// Installed apps send neither limit nor cursor: same list as before.
	if p := get("", http.StatusOK); ids(p) != "[e5 e4 e3 e2 e1]" || p.Count != 5 || p.HasMore || p.NextCursor != "" {
		t.Errorf("unpaged request: got %+v", p)
	}

	p1 := get("&limit=2", http.StatusOK)
	if ids(p1) != "[e5 e4]" || p1.Count != 2 || !p1.HasMore || p1.NextCursor == "" {
		t.Fatalf("page 1: got %+v", p1)
	}
	// An entry written between two requests must not shift the next page.
	add("e6", tenant, base.Add(3*time.Minute))
	p2 := get("&limit=2&cursor="+p1.NextCursor, http.StatusOK)
	if ids(p2) != "[e3 e2]" || !p2.HasMore {
		t.Fatalf("page 2: got %+v", p2)
	}
	p3 := get("&limit=2&cursor="+p2.NextCursor, http.StatusOK)
	if ids(p3) != "[e1]" || p3.HasMore || p3.NextCursor != "" {
		t.Fatalf("page 3: got %+v", p3)
	}
	// A page that ends exactly on the oldest entry is the last one.
	if p := get("&limit=6", http.StatusOK); p.Count != 6 || p.HasMore {
		t.Errorf("exact page: got %+v", p)
	}

	for _, bad := range []string{"%21%21", "bm9waXBl", "eHl6fGUx", "MTIzfA"} {
		get("&cursor="+bad, http.StatusBadRequest)
	}
}

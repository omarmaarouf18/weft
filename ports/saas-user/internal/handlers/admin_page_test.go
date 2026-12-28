package handlers

import (
	"net/http/httptest"
	"testing"
)

func TestAdminPage(t *testing.T) {
	for _, tt := range []struct {
		query       string
		page, limit int64
	}{
		{"", 1, 20},
		{"page=3&limit=50", 3, 50},
		{"page=0&limit=0", 1, 20},
		{"page=x&limit=y", 1, 20},
		{"limit=101", 1, 20},
	} {
		page, limit := adminPage(httptest.NewRequest("GET", "/admin/jobs?"+tt.query, nil))
		if page != tt.page || limit != tt.limit {
			t.Errorf("%q: got page %d limit %d, want %d %d", tt.query, page, limit, tt.page, tt.limit)
		}
	}
	// MongoDB refuses a negative skip, which is what an overflow becomes.
	page, limit := adminPage(httptest.NewRequest("GET", "/admin/jobs?page=9223372036854775807&limit=100", nil))
	if page < 1 || (page-1)*limit < 0 || (page-1)*limit/limit != page-1 {
		t.Errorf("huge page: got page %d limit %d", page, limit)
	}
}

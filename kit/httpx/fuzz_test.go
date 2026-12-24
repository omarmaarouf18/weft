package httpx

import (
	"net/http"
	"net/url"
	"testing"
)

// FuzzPageFrom: whatever the query string and the endpoint's own bounds, the
// page is usable as it is: at least 1, no more items than the endpoint
// allows, and an offset that neither wraps nor goes negative.
func FuzzPageFrom(f *testing.F) {
	for _, q := range []string{
		"", "page=1&limit=10", "page=0&limit=0", "page=-1&limit=-1", "page=9223372036854775807&limit=9223372036854775807",
		"page=9223372036854775808", "page=2147483648&limit=100", "page=1e3", "page=+5", "page=%31", "page=1&page=2",
		"page=1;limit=2", "%", "page=%zz", "limit=101", "limit=100",
	} {
		f.Add(q, 20, 100)
	}
	f.Add("page=5&limit=9223372036854775807", 0, 0)
	f.Add("page=5", -1, -1)
	f.Add("limit=5", 200, 100)
	f.Fuzz(func(t *testing.T, query string, defLimit, maxLimit int) {
		p := PageFrom(&http.Request{URL: &url.URL{RawQuery: query}}, defLimit, maxLimit)
		if p.Page < 1 || p.Page > maxPage {
			t.Fatalf("page %d for %q", p.Page, query)
		}
		if p.Limit < 1 {
			t.Fatalf("limit %d for %q", p.Limit, query)
		}
		if maxLimit >= 1 && p.Limit > max(maxLimit, defLimit) {
			t.Fatalf("limit %d for %q is over the maximum %d (default %d)", p.Limit, query, maxLimit, defLimit)
		}
		off := p.Offset()
		if off < 0 {
			t.Fatalf("offset %d for %+v", off, p)
		}
		// Dividing back proves the product did not wrap.
		if off != maxInt && off/p.Limit != p.Page-1 {
			t.Fatalf("offset %d for %+v", off, p)
		}
	})
}

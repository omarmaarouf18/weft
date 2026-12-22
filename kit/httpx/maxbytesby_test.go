package httpx

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMaxBytesByDecidesFromThePath(t *testing.T) {
	h := MaxBytesBy(func(path string) int64 {
		if strings.Contains(path, "/upload") {
			return 8
		}
		return 0 // default
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	post := func(path, body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		return w.Code
	}
	if got := post("/x/upload", "12345678"); got != 204 {
		t.Errorf("8 bytes on an upload path: %d, want 204", got)
	}
	if got := post("/x/upload", "123456789"); got != 413 {
		t.Errorf("9 bytes on an upload path: %d, want 413", got)
	}
	if got := post("/x", strings.Repeat("a", 2<<20)); got != 413 {
		t.Errorf("2 MiB on the default path: %d, want 413", got)
	}
}

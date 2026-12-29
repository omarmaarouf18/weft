package httpx_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

func ExampleChain() {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := httpx.Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, map[string]string{
				"request_id": httpx.RequestIDFrom(r.Context()),
			})
		}),
		httpx.RequestID(),
		httpx.SecurityHeaders(),
		httpx.Recover(logger),
	)

	req := httptest.NewRequest(http.MethodGet, "/orders", nil)
	req.Header.Set(httpx.HeaderRequestID, "req-42")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	fmt.Println(rec.Code)
	fmt.Println(rec.Header().Get("X-Content-Type-Options"))
	fmt.Println(strings.TrimSpace(rec.Body.String()))
	// Output:
	// 200
	// nosniff
	// {"request_id":"req-42"}
}

func ExampleWriteSafeError() {
	handler := httpx.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalErr := errors.New("mongo: dial tcp 10.0.0.5:27017: connection refused")
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", internalErr)
	}))

	req := httptest.NewRequest(http.MethodGet, "/orders/42", nil)
	req.Header.Set(httpx.HeaderRequestID, "req-99")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var body httpx.SafeError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		panic(err)
	}
	fmt.Println(rec.Code, body.Code, body.Error, body.RequestID)
	// Output:
	// 500 internal_error internal error req-99
}

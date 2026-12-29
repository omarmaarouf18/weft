package service_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

func ExampleMain() {
	service.Main("orders", func(s *service.Service) error {
		s.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, map[string]string{
				"id": r.PathValue("id"),
			})
		})
		return nil
	}, service.BehindGateway(), service.WithoutBus()) // no bus: this service publishes and consumes no events
}

func ExampleNew() {
	env := map[string]string{
		"APP_ENV":   "test",
		"LOG_LEVEL": "error",
	}
	s, err := service.New("orders",
		service.WithGetenv(func(k string) string { return env[k] }),
		service.WithRegistry(obs.NewRegistry()),
	)
	if err != nil {
		panic(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()

	s.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"id": r.PathValue("id"),
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/orders/42", nil)
	req.Header.Set(httpx.HeaderRequestID, "req-1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	fmt.Println(rec.Code)
	fmt.Println(rec.Header().Get(httpx.HeaderRequestID))
	fmt.Println(strings.TrimSpace(rec.Body.String()))
	// Output:
	// 200
	// req-1
	// {"id":"42"}
}

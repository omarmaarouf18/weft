package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type decodeTarget struct {
	Name string `json:"name"`
	N    int    `json:"n"`
}

func TestDecodeJSON(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		limit    int64
		wantErr  bool
		wantCode int
		wantBody string
	}{
		{name: "valid", body: `{"name":"a","n":2}`},
		{name: "valid with trailing whitespace", body: "{\"name\":\"a\"}\n  \n"},
		{name: "empty", body: "", wantErr: true, wantCode: 400, wantBody: ErrCodeInvalidJSON},
		{name: "malformed", body: `{"name":`, wantErr: true, wantCode: 400, wantBody: ErrCodeInvalidJSON},
		{name: "wrong type", body: `{"n":"x"}`, wantErr: true, wantCode: 400, wantBody: ErrCodeInvalidJSON},
		{name: "second value", body: `{"name":"a"}{"name":"b"}`, wantErr: true, wantCode: 400, wantBody: ErrCodeInvalidJSON},
		{name: "trailing garbage", body: `{"name":"a"} x`, wantErr: true, wantCode: 400, wantBody: ErrCodeInvalidJSON},
		{name: "over limit", body: `{"name":"` + strings.Repeat("a", 64) + `"}`, limit: 16, wantErr: true, wantCode: 413, wantBody: ErrCodeBodyTooLarge},
		{name: "trailing data over limit", body: `{"n":1}` + strings.Repeat(" ", 8) + "xxxxxxxx", limit: 12, wantErr: true, wantCode: 413, wantBody: ErrCodeBodyTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			var v decodeTarget
			var err error
			if tc.limit > 0 {
				err = DecodeJSONLimit(rec, req, &v, tc.limit)
			} else {
				err = DecodeJSON(rec, req, &v)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr {
				if rec.Body.Len() != 0 {
					t.Fatalf("wrote a response on success: %q", rec.Body.String())
				}
				if v.Name != "a" {
					t.Fatalf("decoded %+v", v)
				}
				return
			}
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			var body SafeError
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body.Code != tc.wantBody || body.RequestID == "" {
				t.Fatalf("body = %+v", body)
			}
			if strings.Contains(rec.Body.String(), "json:") || strings.Contains(rec.Body.String(), "http:") {
				t.Fatalf("internal error leaked: %s", rec.Body.String())
			}
		})
	}
}

func TestDecodeJSON_TrailingDataError(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`1 2`))
	var v int
	if err := DecodeJSON(httptest.NewRecorder(), req, &v); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("err = %v, want ErrTrailingData", err)
	}
}

func TestDecodeJSON_DefaultLimit(t *testing.T) {
	big := `"` + strings.Repeat("a", int(DefaultJSONLimit)) + `"`
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(big))
	rec := httptest.NewRecorder()
	var v string
	if err := DecodeJSONLimit(rec, req, &v, 0); err == nil {
		t.Fatal("decoded a body over the default limit")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestDecodeJSON_TighterMaxBytesWins(t *testing.T) {
	h := MaxBytes(8, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v decodeTarget
		_ = DecodeJSON(w, r, &v)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"name":"abcdefgh"}`)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

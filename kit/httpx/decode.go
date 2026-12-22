package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// DefaultJSONLimit is the body cap DecodeJSON applies: 1 MiB, the same
// default as MaxBytes.
const DefaultJSONLimit int64 = 1 << 20

// ErrTrailingData reports a body that holds more than one JSON value.
var ErrTrailingData = errors.New("httpx: request body has data after the JSON value")

// DecodeJSON decodes the request body into v, capped at DefaultJSONLimit.
// See DecodeJSONLimit.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return DecodeJSONLimit(w, r, v, DefaultJSONLimit)
}

// DecodeJSONLimit decodes exactly one JSON value from the request body into
// v, reading at most limit bytes (limit <= 0 means DefaultJSONLimit). A
// tighter cap already set by MaxBytes still applies.
//
// On failure it has already answered the client through WriteSafeError and
// returns the cause, so the handler only returns:
//
//	if err := httpx.DecodeJSON(w, r, &req); err != nil {
//		return
//	}
//
// A body over the limit is answered 413 body_too_large; an empty, malformed
// or mistyped body, or one with data after the value, 400 invalid_json.
func DecodeJSONLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	if limit <= 0 {
		limit = DefaultJSONLimit
	}
	err := decodeOne(http.MaxBytesReader(w, r.Body, limit), v)
	if err == nil {
		return nil
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		WriteSafeError(w, r, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "request body too large", err)
	} else {
		WriteSafeError(w, r, http.StatusBadRequest, ErrCodeInvalidJSON, "invalid request body", err)
	}
	return err
}

func decodeOne(body io.Reader, v any) error {
	dec := json.NewDecoder(body)
	if err := dec.Decode(v); err != nil {
		return err
	}
	// A second Decode must hit EOF: anything else is trailing data, or the
	// size limit tripping on it.
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return ErrTrailingData
	default:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return err
		}
		return ErrTrailingData
	}
}

// Package svcclient is the one way a service calls another over HTTP.
//
// Every call gets, without the caller doing anything:
//
//   - mutual TLS outside dev (tlsx policy)
//
//   - the internal service token header
//
//   - the request id and W3C trace context of the incoming request
//
//   - per-attempt timeout, retries with jittered backoff for GET/HEAD, and a
//     circuit breaker per target service
//
//   - a response size cap
//
//     users, _ := svcclient.New(svcclient.Options{Name: "user-service", BaseURL: cfg.UserURL, ...})
//     var u User
//     err := users.Get(ctx, "/internal/users/"+id, &u)
package svcclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/resilience"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

// Options configures a Client.
type Options struct {
	// Name of the target service (circuit-breaker name, error messages).
	Name string
	// BaseURL such as https://user-service:8443.
	BaseURL string
	// TLS is the client TLS config (from tlsx.ClientConfig); nil = plain.
	TLS *tls.Config
	// MaxRetries for GET/HEAD: 0 means the default of 2, a negative value
	// turns retries off (one attempt). Other methods are never retried.
	MaxRetries int
	// AttemptTimeout bounds time to response headers per attempt (default 5s).
	AttemptTimeout time.Duration
	// MaxResponseBytes caps the response body (default 4 MiB). Reading past
	// the cap fails with ErrResponseTooLarge.
	MaxResponseBytes int64
	// Transport overrides the base transport (tests).
	Transport http.RoundTripper
}

// Client calls one target service.
type Client struct {
	name string
	base *url.URL
	rc   *resilience.Client
	max  int64
}

// ErrResponseTooLarge is the error a read of a response body returns (never a
// clean EOF) once the body exceeds Options.MaxResponseBytes. Test for it with
// errors.Is.
var ErrResponseTooLarge = resilience.ErrResponseTooLarge

// StatusError is returned for non-2xx responses. Body holds at most the
// first 4 KiB, for logging.
type StatusError struct {
	Service string
	Method  string
	Path    string
	Status  int
	Body    []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("svcclient: %s %s %s: HTTP %d", e.Service, e.Method, e.Path, e.Status)
}

// StatusOf returns the HTTP status carried by err, or 0.
func StatusOf(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// New validates o and builds a Client.
func New(o Options) (*Client, error) {
	if o.Name == "" {
		return nil, errors.New("svcclient: name is required")
	}
	u, err := url.Parse(strings.TrimRight(o.BaseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("svcclient: %s: base URL must be absolute (got %q)", o.Name, o.BaseURL)
	}
	switch {
	case o.MaxRetries == 0:
		o.MaxRetries = 2
	case o.MaxRetries < 0:
		o.MaxRetries = 0
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = 5 * time.Second
	}
	if o.MaxResponseBytes <= 0 {
		o.MaxResponseBytes = 4 << 20
	}
	base := o.Transport
	if base == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.MaxIdleConnsPerHost = 32
		base = tlsx.Transport(t, o.TLS)
	}
	hc := &http.Client{Transport: obs.Transport(base)}
	rc := resilience.NewClient(hc, o.Name, o.MaxRetries, o.AttemptTimeout).WithMaxResponseBytes(o.MaxResponseBytes)
	return &Client{name: o.Name, base: u, rc: rc, max: o.MaxResponseBytes}, nil
}

// Get decodes the JSON response of GET path into out (out may be nil).
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.Do(ctx, http.MethodGet, path, nil, out)
}

// Post sends in as JSON and decodes the response into out.
func (c *Client) Post(ctx context.Context, path string, in, out any) error {
	return c.Do(ctx, http.MethodPost, path, in, out)
}

// Put sends in as JSON and decodes the response into out.
func (c *Client) Put(ctx context.Context, path string, in, out any) error {
	return c.Do(ctx, http.MethodPut, path, in, out)
}

// Delete calls DELETE path.
func (c *Client) Delete(ctx context.Context, path string) error {
	return c.Do(ctx, http.MethodDelete, path, nil, nil)
}

// Do performs one JSON call. A non-2xx response returns *StatusError.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("svcclient: %s: encode request: %w", c.name, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := c.NewRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &StatusError{Service: c.name, Method: method, Path: req.URL.Path, Status: resp.StatusCode, Body: snippet}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("svcclient: %s %s %s: decode response: %w", c.name, method, req.URL.Path, err)
	}
	return nil
}

// NewRequest builds a request against the target. Use it with Send for
// non-JSON calls (streams, uploads).
func (c *Client) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	rel, err := url.Parse(path)
	if err != nil || rel.IsAbs() || rel.Host != "" {
		return nil, fmt.Errorf("svcclient: %s: path must be relative (got %q)", c.name, path)
	}
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + "/" + strings.TrimLeft(rel.Path, "/")
	u.RawQuery = rel.RawQuery
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("svcclient: %s: %w", c.name, err)
	}
	if id := httpx.RequestIDFrom(ctx); id != "" {
		req.Header.Set(httpx.HeaderRequestID, id)
	}
	return req, nil
}

// Send executes req through the resilience layer.
func (c *Client) Send(req *http.Request) (*http.Response, error) {
	resp, err := c.rc.Do(req)
	if err != nil {
		var up *resilience.UpstreamStatusError
		if errors.As(err, &up) {
			return nil, &StatusError{Service: c.name, Method: req.Method, Path: req.URL.Path, Status: up.Status}
		}
		return nil, fmt.Errorf("svcclient: %s %s %s: %w", c.name, req.Method, req.URL.Path, err)
	}
	return resp, nil
}

// Command wsprobe is the WebSocket check of scripts/smoke.sh: bash cannot
// hold a WebSocket open and see how it ends, so this small client does.
//
// It signs in nothing itself; it gets an access token and checks, against the
// running stack through the gateway, that
//
//  1. /notifications/ws accepts the token and the socket stays open,
//  2. when -notify-url is set, a notification posted to the service's
//     internal route (with the client certificate -cert/-key) arrives on the
//     socket, so the socket is live and not merely connected,
//  3. logging out (POST /auth/logout) makes the server close the socket, and
//  4. the same token no longer opens a new socket (401 on the upgrade).
//
// Usage:
//
//	wsprobe -api https://localhost:8080/api/v1 -token "$ACCESS" -ca deploy/certs/ca.crt \
//	  -user "$USER_ID" -notify-url https://localhost:18082/internal/notifications \
//	  -cert deploy/certs/caller.crt -key deploy/certs/caller.key
//
// It prints one "ok:" line per step and exits 1 with "wsprobe: ..." on the
// first failure. The token is never printed.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "wsprobe:", err)
		os.Exit(1)
	}
}

type options struct {
	api, token, ca       string
	notifyURL, cert, key string
	user                 string
	closeWithin          time.Duration
}

func run(args []string, out io.Writer) error {
	var o options
	fs := flag.NewFlagSet("wsprobe", flag.ContinueOnError)
	fs.StringVar(&o.api, "api", "", "gateway API base URL, for example https://localhost:8080/api/v1")
	fs.StringVar(&o.token, "token", "", "access token of the session to log out")
	fs.StringVar(&o.ca, "ca", "", "PEM file of the CA that signed the gateway certificate (https/wss)")
	fs.StringVar(&o.notifyURL, "notify-url", "", "notification service /internal/notifications URL; enables the push check")
	fs.StringVar(&o.cert, "cert", "", "client certificate for -notify-url (with -key)")
	fs.StringVar(&o.key, "key", "", "client key for -notify-url")
	fs.StringVar(&o.user, "user", "", "user id the pushed notification is for (with -notify-url)")
	fs.DurationVar(&o.closeWithin, "close-within", 10*time.Second, "how long the server may take to close the socket after logout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.api == "" || o.token == "" {
		return errors.New("-api and -token are required")
	}
	if o.notifyURL != "" && o.user == "" {
		return errors.New("-notify-url needs -user")
	}
	if (o.cert == "") != (o.key == "") {
		return errors.New("-cert and -key go together")
	}
	return probe(context.Background(), o, out)
}

func probe(ctx context.Context, o options, out io.Writer) error {
	base, err := tlsConfig(o.ca, "", "")
	if err != nil {
		return err
	}
	httpc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: base}}
	dialer := &websocket.Dialer{HandshakeTimeout: 10 * time.Second, TLSClientConfig: base}

	wsURL, err := socketURL(o.api)
	if err != nil {
		return err
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL+"?token="+url.QueryEscape(o.token), nil)
	if err != nil {
		return fmt.Errorf("open the socket: %w%s", err, statusOf(resp))
	}
	defer func() { _ = conn.Close() }()
	frames := make(chan []byte, 8)
	ended := make(chan error, 1)
	go func() {
		for {
			_, b, err := conn.ReadMessage()
			if err != nil {
				ended <- err
				return
			}
			frames <- b
		}
	}()
	fmt.Fprintln(out, "  ok: socket opened through the gateway")

	if o.notifyURL != "" {
		if err := push(ctx, o, frames, ended, out); err != nil {
			return err
		}
	} else {
		select {
		case err := <-ended:
			return fmt.Errorf("the socket closed on its own: %w", err)
		case <-time.After(time.Second):
			fmt.Fprintln(out, "  ok: socket stayed open for 1s")
		}
	}

	started := time.Now()
	if err := logout(ctx, httpc, o, out); err != nil {
		return err
	}
	select {
	case err := <-ended:
		fmt.Fprintf(out, "  ok: server closed the socket %dms after logout (%v)\n", time.Since(started).Milliseconds(), shortErr(err))
	case <-time.After(o.closeWithin):
		return fmt.Errorf("the socket was still open %v after logout", o.closeWithin)
	}

	c2, resp, err := dialer.DialContext(ctx, wsURL+"?token="+url.QueryEscape(o.token), nil)
	if err == nil {
		_ = c2.Close()
		return errors.New("a socket opened with the logged-out token")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("logged-out token: want 401 on the upgrade, got: %w%s", err, statusOf(resp))
	}
	fmt.Fprintln(out, "  ok: the logged-out token is refused on a new socket (401)")
	return nil
}

// push posts a notification through the internal route with a service
// certificate and waits for it on the open socket.
func push(ctx context.Context, o options, frames <-chan []byte, ended <-chan error, out io.Writer) error {
	cfg, err := tlsConfig(o.ca, o.cert, o.key)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	title := fmt.Sprintf("wsprobe-%d", time.Now().UnixNano())
	body, _ := json.Marshal(map[string]string{"user_id": o.user, "title": title, "body": "smoke"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.notifyURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("post the notification: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("post the notification: want 201, got %d", resp.StatusCode)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case b := <-frames:
			if strings.Contains(string(b), title) {
				fmt.Fprintln(out, "  ok: the pushed notification arrived on the socket")
				return nil
			}
		case err := <-ended:
			return fmt.Errorf("the socket closed before the notification arrived: %w", err)
		case <-deadline:
			return errors.New("the pushed notification never arrived on the socket")
		}
	}
}

func logout(ctx context.Context, c *http.Client, o options, out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.api, "/")+"/auth/logout", http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+o.token)
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("log out: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("log out: want 204, got %d", resp.StatusCode)
	}
	fmt.Fprintln(out, "  ok: logged out")
	return nil
}

// socketURL turns the gateway API URL into the notification socket URL.
func socketURL(api string) (string, error) {
	u, err := url.Parse(strings.TrimRight(api, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("-api %q is not a URL", api)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("-api must be http or https, got %q", u.Scheme)
	}
	u.Path += "/notifications/ws"
	return u.String(), nil
}

// tlsConfig trusts the CA in caFile (empty: system roots) and presents the
// client certificate when both cert and key are set.
func tlsConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) // #nosec G304 -- a path given on the command line by the test operator
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificate in %s", caFile)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

func statusOf(r *http.Response) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf(" (HTTP %d)", r.StatusCode)
}

// shortErr keeps the close frame's code, not a long network error.
func shortErr(err error) string {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return fmt.Sprintf("close code %d", ce.Code)
	}
	return err.Error()
}

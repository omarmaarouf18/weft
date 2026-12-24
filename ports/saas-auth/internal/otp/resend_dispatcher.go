package otp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// resendEndpoint is Resend's send-email API.
const resendEndpoint = "https://api.resend.com/emails"

// ResendDispatcher sends OTP codes by email through Resend's HTTP API. It
// calls the one endpoint it needs directly instead of pulling in the vendor
// SDK, which wraps the same request.
type ResendDispatcher struct {
	apiKey    string
	fromEmail string
	endpoint  string
	client    *http.Client
	log       *slog.Logger
}

// NewResendDispatcher builds a dispatcher for apiKey sending from fromEmail.
func NewResendDispatcher(apiKey, fromEmail string, log *slog.Logger) *ResendDispatcher {
	if log == nil {
		log = slog.Default()
	}
	return &ResendDispatcher{
		apiKey: apiKey, fromEmail: fromEmail, endpoint: resendEndpoint, log: log,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

// WithEndpoint points the dispatcher at another URL and client (tests).
func (r *ResendDispatcher) WithEndpoint(endpoint string, client *http.Client) *ResendDispatcher {
	r.endpoint = endpoint
	if client != nil {
		r.client = client
	}
	return r
}

// Name returns "Resend".
func (r *ResendDispatcher) Name() string { return "Resend" }

type resendRequest struct {
	From    string   `json:"from"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	HTML    string   `json:"html"`
	Text    string   `json:"text"`
}

// stripLineBreaks removes the characters that would let a value end a header
// line or a log line.
func stripLineBreaks(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
}

// Dispatch emails the code to destination. The address and the code are not
// logged; the message id Resend returns is.
func (r *ResendDispatcher) Dispatch(destination, code string) error {
	dest, code := stripLineBreaks(destination), stripLineBreaks(code)
	if dest == "" {
		return fmt.Errorf("resend: destination email is required")
	}
	if code == "" {
		return fmt.Errorf("resend: OTP code is required")
	}
	return r.send("otp email dispatched", resendRequest{
		To: []string{dest}, Subject: "Your Waddify verification code",
		HTML: fmt.Sprintf("<p>Your verification code is: <strong>%s</strong>. It expires in 5 minutes.</p><p>If you did not request this code, you can safely ignore this email — no account changes will be made.</p>", html.EscapeString(code)),
		Text: fmt.Sprintf("Your verification code is: %s. It expires in 5 minutes. If you did not request this code, you can safely ignore this email — no account changes will be made.", code),
	})
}

// NotifyEmailChange warns oldEmail about a change to newEmail, which is shown
// masked: the reader may no longer be the owner of the mailbox.
func (r *ResendDispatcher) NotifyEmailChange(oldEmail, newEmail string, stage EmailChangeStage) error {
	dest := stripLineBreaks(oldEmail)
	if dest == "" {
		return fmt.Errorf("resend: destination email is required")
	}
	subject := "Your Waddify email address is about to change"
	text := fmt.Sprintf("Someone signed in to your account asked to change its email address to %s. If this was not you, reset your password now: it signs out every device and stops the change.", maskEmail(newEmail))
	if stage == EmailChangeDone {
		subject = "Your Waddify email address was changed"
		text = fmt.Sprintf("The email address of your account was changed to %s. If this was not you, contact support right away.", maskEmail(newEmail))
	}
	return r.send("email change notice dispatched", resendRequest{
		To: []string{dest}, Subject: subject, HTML: "<p>" + html.EscapeString(text) + "</p>", Text: text,
	})
}

// maskEmail keeps the first letter and the domain: a***@example.com.
func maskEmail(email string) string {
	local, domain, ok := strings.Cut(stripLineBreaks(email), "@")
	if !ok || local == "" {
		return "a new address"
	}
	first, _ := utf8.DecodeRuneInString(local)
	return string(first) + "***@" + domain
}

func (r *ResendDispatcher) send(logMsg string, m resendRequest) error {
	m.From = stripLineBreaks(r.fromEmail)
	body, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("resend email dispatch failed: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("resend email dispatch failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("resend email dispatch failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("resend email dispatch failed: status %d", resp.StatusCode)
	}
	var sent struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &sent)
	r.log.Info(logMsg, slog.String("id", stripLineBreaks(sent.ID)))
	return nil
}

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/fcm"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/templates"
)

// maxConcurrentPushes bounds the mobile pushes in flight at once, so a large
// admin fan-out does not open thousands of connections to FCM.
const maxConcurrentPushes = 16

// pushParamsAllowList are the Params keys forwarded in the FCM data payload:
// only what the app needs to route a tap. Free-text params are excluded to
// keep the payload far under FCM's 4096-byte limit.
var pushParamsAllowList = map[string]bool{"variant": true, "ticket_id": true, "deep_link": true}

// Pusher sends a notification to the devices of its recipients.
type Pusher struct {
	disp fcm.Dispatcher
	auth *svcclient.Client
	log  *slog.Logger
	sem  chan struct{}
}

// NewPusher returns a Pusher; a disabled dispatcher makes Dispatch a no-op.
func NewPusher(disp fcm.Dispatcher, auth *svcclient.Client, log *slog.Logger) *Pusher {
	return &Pusher{disp: disp, auth: auth, log: log, sem: make(chan struct{}, maxConcurrentPushes)}
}

// Dispatch pushes n in the background. Only notifications with an explicit
// recipient (user_id, user_ids) are pushed.
func (p *Pusher) Dispatch(n Notification) {
	if p == nil || p.disp == nil || !p.disp.IsEnabled() {
		return
	}
	go func() {
		p.sem <- struct{}{}
		defer func() { <-p.sem }()
		defer func() {
			if r := recover(); r != nil {
				p.log.Error("push dispatch panicked", slog.Any("panic", r))
			}
		}()
		p.send(n)
	}()
}

type pushTarget struct{ Token, Locale string }

func (p *Pusher) send(n Notification) {
	var users []string
	if n.UserID != "" {
		users = append(users, n.UserID)
	}
	for _, uid := range n.UserIDs {
		if uid != "" && uid != n.UserID {
			users = append(users, uid)
		}
	}
	if len(users) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data := pushData(n)
	for _, uid := range users {
		targets, err := p.targets(ctx, uid)
		if err != nil {
			p.log.Warn("push: device tokens unavailable", slog.String("user_id", clean(uid)), slog.String("error", err.Error()))
			continue
		}
		for _, t := range targets {
			title, body := pushText(n, t.Locale)
			stale, err := p.disp.SendPush(ctx, t.Token, title, body, data)
			switch {
			case stale:
				// The token stays registered if this fails, and every
				// following notification retries it.
				if err := p.unregister(ctx, t.Token); err != nil {
					p.log.Warn("push: stale token cleanup failed", slog.String("user_id", clean(uid)), slog.String("error", err.Error()))
				}
			case err != nil:
				p.log.Warn("push failed", slog.String("user_id", clean(uid)), slog.String("error", err.Error()))
			}
		}
	}
}

// targets are the user's device tokens with the app language each registered.
func (p *Pusher) targets(ctx context.Context, userID string) ([]pushTarget, error) {
	var u struct {
		DeviceTokens []struct {
			Token  string `json:"token"`
			Locale string `json:"locale"`
		} `json:"device_tokens"`
	}
	if err := p.auth.Get(ctx, "/auth/user?id="+url.QueryEscape(userID), &u); err != nil {
		return nil, err
	}
	out := make([]pushTarget, 0, len(u.DeviceTokens))
	for _, d := range u.DeviceTokens {
		if strings.TrimSpace(d.Token) != "" {
			out = append(out, pushTarget{Token: d.Token, Locale: d.Locale})
		}
	}
	return out, nil
}

// unregister asks auth-service to drop a stale device token (from every user
// that still holds it).
func (p *Pusher) unregister(ctx context.Context, token string) error {
	return p.auth.Post(ctx, "/auth/internal/device-token/unregister", map[string]string{"token": token}, nil)
}

// pushText is the title and body for a device with locale: the template of
// n's type in that language, else the sender's text (legacy devices without
// a locale, types without a template).
func pushText(n Notification, locale string) (string, string) {
	if t, ok := templates.Render(n.Type, locale, n.Params); ok {
		return t.Title, t.Body
	}
	return n.Title, n.Body
}

// pushData is the FCM data payload of n.
func pushData(n Notification) map[string]string {
	data := map[string]string{"id": n.ID, "type": n.Type, "tenant_id": n.TenantID}
	if n.JobID != "" {
		data["job_id"] = n.JobID
		data["event_type"] = JobEventType(n.Type, n.JobID)
	}
	if n.Type == "admin_announcement" {
		data["event_type"] = "admin_announcement"
		if dl := n.Params["deep_link"]; dl != "" {
			data["deep_link"] = dl
		}
	}
	filtered := map[string]string{}
	for k, v := range n.Params {
		if pushParamsAllowList[k] && v != "" {
			filtered[k] = v
		}
	}
	if len(filtered) > 0 {
		if b, err := json.Marshal(filtered); err == nil {
			data["params"] = string(b)
		}
	}
	return data
}

// fcmSettings are the FCM environment settings.
type fcmSettings struct {
	saJSON, projectID, endpoint, apiBase, status string
}

// loadFCM reads the FCM settings. The service-account key comes from, in
// order: FCM_SERVICE_ACCOUNT_JSON, FCM_CREDENTIALS_JSON (raw JSON), or
// FCM_SERVICE_ACCOUNT_JSON_B64 (base64 of the key file). FCM_PROJECT_ID
// defaults to the key's project_id. A missing or unusable key disables push
// without failing startup, unless FCM_ENDPOINT_URL points at an internal
// relay, which needs no key. The status never contains key material, and the
// key variables are read as secrets, so env.Redact hides them.
func loadFCM(env *config.Env) fcmSettings {
	trim := func(k string) string { return strings.TrimSpace(env.String(k, "")) }
	endpoint := trim("FCM_ENDPOINT_URL")
	projectID := trim("FCM_PROJECT_ID")
	saJSON := env.OptionalBlob("FCM_SERVICE_ACCOUNT_JSON")
	if saJSON == "" {
		saJSON = env.OptionalBlob("FCM_CREDENTIALS_JSON")
	}
	source, reason := "FCM_SERVICE_ACCOUNT_JSON", ""
	if saJSON == "" {
		if b64 := env.OptionalBlob("FCM_SERVICE_ACCOUNT_JSON_B64"); b64 != "" {
			source = "FCM_SERVICE_ACCOUNT_JSON_B64"
			if dec, err := decodeBase64(b64); err != nil {
				reason = source + " is not valid base64"
			} else {
				saJSON = string(dec)
			}
		}
	}
	if reason == "" && saJSON != "" {
		var sa struct {
			Type        string `json:"type"`
			ProjectID   string `json:"project_id"`
			ClientEmail string `json:"client_email"`
			PrivateKey  string `json:"private_key"`
		}
		switch {
		case json.Unmarshal([]byte(saJSON), &sa) != nil:
			reason = source + " is not valid JSON"
		case sa.Type != "service_account" || sa.ClientEmail == "" || sa.PrivateKey == "":
			reason = source + " is not a service-account key (needs type service_account, client_email, private_key)"
		case projectID == "" && sa.ProjectID == "":
			reason = "no FCM_PROJECT_ID and no project_id in " + source
		case projectID == "":
			projectID = sa.ProjectID
		}
	}
	if reason == "" && saJSON == "" {
		reason = "no FCM service-account key (set FCM_SERVICE_ACCOUNT_JSON_B64)"
	}
	f := fcmSettings{saJSON: saJSON, projectID: projectID, endpoint: endpoint, apiBase: trim("FCM_API_BASE_URL")}
	switch {
	case endpoint != "":
		f.status = "push enabled (internal relay FCM_ENDPOINT_URL)"
	case reason != "":
		f.saJSON, f.projectID = "", ""
		f.status = "push disabled: " + reason
	default:
		f.status = fmt.Sprintf("push key loaded (project %s)", projectID)
	}
	return f
}

// decodeBase64 decodes standard base64, padded or not, ignoring whitespace
// and line breaks.
func decodeBase64(s string) ([]byte, error) {
	s = strings.Join(strings.Fields(s), "")
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

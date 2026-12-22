package main

import (
	"slices"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/templates"
)

// Role is the session pool a client belongs to.
type Role string

// The roles notifications are scoped by.
const (
	RoleOwner    Role = "owner"
	RoleEmployee Role = "employee"
	RoleClient   Role = "client"
)

// roleOf maps the role auth-service reports to a pool: owner and employee
// are themselves, every other value (user, client, unknown) is a client.
func roleOf(authRole string) Role {
	switch authRole {
	case "owner":
		return RoleOwner
	case "employee":
		return RoleEmployee
	default:
		return RoleClient
	}
}

// Notification is the payload broadcast to connected clients and published
// between instances. Its JSON is the contract of the original service.
type Notification struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`              // "job_alert", "status_update", "system", "popup", ...
	TenantID  string    `json:"tenant_id"`         // scope to tenant
	UserID    string    `json:"user_id,omitempty"` // target user ID if single recipient
	UserIDs   []string  `json:"user_ids,omitempty"`
	JobID     string    `json:"job_id,omitempty"`
	Global    bool      `json:"global"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Roles     []Role    `json:"roles"`
	Timestamp time.Time `json:"timestamp"`
	// Params are the sender's named values for the push templates
	// (fare, reason, ticket_id, variant, ...). Title and Body stay the
	// sender's English text.
	Params map[string]string `json:"params,omitempty"`
}

// ClientNotification is the wire shape delivered to clients: no routing
// metadata (other recipients, role or global targeting).
type ClientNotification struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	TenantID  string    `json:"tenant_id"`
	UserID    string    `json:"user_id,omitempty"`
	JobID     string    `json:"job_id,omitempty"`
	EventType string    `json:"event_type,omitempty"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Timestamp time.Time `json:"timestamp"`
	// Params and Texts: the template parameters and the title and body in
	// each app language ("ar", "en"), when the type has a template.
	Params map[string]string         `json:"params,omitempty"`
	Texts  map[string]templates.Text `json:"texts,omitempty"`
}

// ToClient projects n to the client-safe shape. Routing (pub/sub fan-out,
// per-client filtering) runs on the full Notification before this.
func (n Notification) ToClient() ClientNotification {
	return ClientNotification{
		ID: n.ID, Type: n.Type, TenantID: n.TenantID, UserID: n.UserID, JobID: n.JobID,
		EventType: JobEventType(n.Type, n.JobID), Title: n.Title, Body: n.Body,
		Timestamp: n.Timestamp, Params: n.Params, Texts: templates.RenderAll(n.Type, n.Params),
	}
}

// JobEventType is the stable event_type of a notification: the type itself
// for every notification about one job (it carries a job_id),
// "admin_announcement" for admin notifications, empty otherwise. It is
// derived, never stored, so history written before the field existed has it.
func JobEventType(notifType, jobID string) string {
	if notifType == "admin_announcement" {
		return "admin_announcement"
	}
	if jobID == "" {
		return ""
	}
	return notifType
}

// matches reports whether n goes to a client, recipient first:
//   - when n names roles, the client's role must be one of them;
//   - a notification with an explicit recipient (user_id, or user_ids)
//     belongs to that user whatever its tenant_id;
//   - tenant scoping applies only to broadcasts without a recipient;
//   - global notifications reach every tenant.
func (n Notification) matches(c *client) bool {
	if c == nil {
		return false
	}
	if len(n.Roles) > 0 && !slices.Contains(n.Roles, c.role) {
		return false
	}
	if n.UserID != "" || len(n.UserIDs) > 0 {
		if c.userID == "" {
			return false
		}
		return (n.UserID != "" && c.userID == n.UserID) || slices.Contains(n.UserIDs, c.userID)
	}
	return n.Global || c.tenantID == n.TenantID
}

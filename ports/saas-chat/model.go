package main

import "time"

// Message is one chat event. Its JSON shape is the saas-core wire format
// (clients and the reviewer console depend on it).
type Message struct {
	ID             string     `json:"id,omitempty"`
	Channel        string     `json:"channel"`
	SenderID       string     `json:"sender_id,omitempty"`
	SenderUsername string     `json:"sender_username,omitempty"`
	Content        string     `json:"content,omitempty"`
	Type           string     `json:"type,omitempty"` // message | attachment | system | ticket_resolution | location_update
	Latitude       *float64   `json:"latitude,omitempty"`
	Longitude      *float64   `json:"longitude,omitempty"`
	EmployeeID     string     `json:"employee_id,omitempty"`
	AttachmentKey  string     `json:"-"` // storage key: server side only
	AttachmentURL  string     `json:"attachment_url,omitempty"`
	AttachmentName string     `json:"attachment_name,omitempty"`
	AttachmentType string     `json:"attachment_type,omitempty"`
	AttachmentSize int64      `json:"attachment_size,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
}

// Ticket statuses.
const (
	StatusPending  = "pending"
	StatusAssigned = "assigned"
	StatusResolved = "resolved"
)

// Ticket is a support ticket (collection complaint_tickets).
type Ticket struct {
	ID               string     `bson:"_id" json:"ticket_id"`
	CustomerID       string     `bson:"customer_id" json:"customer_id"`
	AssignedAgentID  string     `bson:"assigned_agent_id,omitempty" json:"assigned_agent_id,omitempty"`
	AssignedReviewer string     `bson:"assigned_reviewer,omitempty" json:"assigned_reviewer,omitempty"`
	ContextID        string     `bson:"context_id,omitempty" json:"context_id,omitempty"`
	Subject          string     `bson:"subject,omitempty" json:"subject,omitempty"`
	Status           string     `bson:"status" json:"status"`
	ResolutionNote   string     `bson:"resolution_note,omitempty" json:"resolution_note,omitempty"`
	ResolvedBy       string     `bson:"resolved_by,omitempty" json:"resolved_by,omitempty"`
	ResolvedAt       *time.Time `bson:"resolved_at,omitempty" json:"resolved_at,omitempty"`
	CreatedAt        time.Time  `bson:"created_at" json:"created_at"`
	UpdatedAt        time.Time  `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

// HasMember reports whether userID may read and write the ticket's channel.
func (t *Ticket) HasMember(userID string) bool {
	return userID != "" && (userID == t.CustomerID || userID == t.AssignedAgentID || userID == t.AssignedReviewer)
}

// Agent is a support operator (collection support_agents). Token holds the
// SHA-256 of the bearer credential and is never serialized.
type Agent struct {
	ID              string `bson:"_id" json:"agent_id"`
	Status          string `bson:"status" json:"status"`
	CurrentTicketID string `bson:"current_ticket_id,omitempty" json:"current_ticket_id,omitempty"`
	Token           string `bson:"token" json:"-"`
}

// AuditRecord is one reviewer action (collection admin_audit), merged by
// auth-service's GET /admin/audit.
type AuditRecord struct {
	ID         string    `bson:"_id" json:"id"`
	Source     string    `bson:"source" json:"source"`
	ActorID    string    `bson:"actor_id" json:"actor_id"`
	Action     string    `bson:"action" json:"action"`
	TargetType string    `bson:"target_type" json:"target_type"`
	TargetID   string    `bson:"target_id" json:"target_id"`
	Reason     string    `bson:"reason,omitempty" json:"reason,omitempty"`
	Details    string    `bson:"details,omitempty" json:"details,omitempty"`
	RequestID  string    `bson:"request_id" json:"request_id"`
	CreatedAt  time.Time `bson:"created_at" json:"created_at"`
}

// AuditFilter narrows ListAudit; empty fields match everything.
type AuditFilter struct {
	ActorIDs         []string // any of these reviewers
	Action, TargetID string
	From, To         *time.Time
}

// Page is a 1-based page request.
type Page struct{ Page, Limit int64 }

func (p Page) normalize() Page {
	if p.Page < 1 {
		p.Page = 1
	}
	if p.Limit < 1 || p.Limit > 100 {
		p.Limit = 20
	}
	return p
}

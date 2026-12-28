package store

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"
)

// Memory is an in-process Store with the semantics of MongoDB: the unit tests and local runs use it,
// and one contract test runs the same assertions on both (store_test.go). It keeps no TTL.
type Memory struct {
	mu     sync.Mutex
	notifs map[string]*Notification
	sends  map[string]*AdminNotificationSend
	audit  []AdminAuditRecord
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{notifs: map[string]*Notification{}, sends: map[string]*AdminNotificationSend{}}
}

// Close does nothing.
func (m *Memory) Close(context.Context) error { return nil }

func clone(n *Notification) Notification {
	c := *n
	c.UserIDs = slices.Clone(n.UserIDs)
	c.Roles = slices.Clone(n.Roles)
	c.ReadBy = slices.Clone(n.ReadBy)
	c.DismissedBy = slices.Clone(n.DismissedBy)
	if n.Params != nil {
		c.Params = make(map[string]string, len(n.Params))
		for k, v := range n.Params {
			c.Params[k] = v
		}
	}
	return c
}

// InsertNotification stores a notification (a duplicate id is an error, as with MongoDB's _id).
func (m *Memory) InsertNotification(_ context.Context, n *Notification) error {
	if n == nil {
		return errors.New("notification cannot be nil")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := clone(n)
	if c.ID == "" {
		c.ID = "notif-" + time.Now().UTC().Format("20060102150405.000000000")
	}
	if _, dup := m.notifs[c.ID]; dup {
		return errors.New("duplicate key: " + c.ID)
	}
	if c.Timestamp.IsZero() {
		c.Timestamp = time.Now().UTC()
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	m.notifs[c.ID] = &c
	n.ID, n.Timestamp, n.CreatedAt = c.ID, c.Timestamp, c.CreatedAt
	return nil
}

// visible lists the notifications a user may see, newest first (dismissed ones excluded).
func (m *Memory) visible(tenantID, userID string, roles []string) []*Notification {
	var out []*Notification
	for _, n := range m.notifs {
		if MatchesUser(n, tenantID, userID, roles) && !(userID != "" && slices.Contains(n.DismissedBy, userID)) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	return out
}

// ListForUser lists a user's notifications, newest first, at most limit (default 30, cap 100).
func (m *Memory) ListForUser(_ context.Context, tenantID, userID string, roles []string, limit int, before *time.Time) ([]Notification, error) {
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Notification{}
	for _, n := range m.visible(tenantID, userID, roles) {
		if before != nil && !before.IsZero() && !n.Timestamp.Before(*before) {
			continue
		}
		if len(out) == limit {
			break
		}
		c := clone(n)
		c.IsRead = userID != "" && slices.Contains(n.ReadBy, userID)
		out = append(out, c)
	}
	return out, nil
}

// ListUnreadSince lists what a user has not read or dismissed since a time, oldest first (cap 100, the newest).
func (m *Memory) ListUnreadSince(_ context.Context, tenantID, userID string, roles []string, since time.Time, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Notification{}
	for _, n := range m.visible(tenantID, userID, roles) {
		if n.Timestamp.Before(since) || slices.Contains(n.ReadBy, userID) {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, clone(n))
	}
	slices.Reverse(out)
	return out, nil
}

// ListByJobID lists the notifications about a job, oldest first, at most 50.
func (m *Memory) ListByJobID(_ context.Context, jobID string, limit int) ([]Notification, error) {
	if jobID == "" {
		return []Notification{}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []*Notification
	for _, n := range m.notifs {
		if n.JobID == jobID {
			all = append(all, n)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Timestamp.Before(all[j].Timestamp) })
	out := []Notification{}
	for _, n := range all {
		if len(out) == limit {
			break
		}
		out = append(out, clone(n))
	}
	return out, nil
}

func (m *Memory) find(tenantID, userID string, roles []string, id string) *Notification {
	n := m.notifs[id]
	if n == nil || !MatchesUser(n, tenantID, userID, roles) {
		return nil
	}
	return n
}

// MarkRead adds userID to the notification's read_by.
func (m *Memory) MarkRead(_ context.Context, tenantID, userID string, roles []string, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.find(tenantID, userID, roles, id)
	if n == nil {
		return ErrNotFound
	}
	if !slices.Contains(n.ReadBy, userID) {
		n.ReadBy = append(n.ReadBy, userID)
	}
	return nil
}

// MarkAllRead marks every visible, unread notification read for userID.
func (m *Memory) MarkAllRead(_ context.Context, tenantID, userID string, roles []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.visible(tenantID, userID, roles) {
		if !slices.Contains(n.ReadBy, userID) {
			n.ReadBy = append(n.ReadBy, userID)
		}
	}
	return nil
}

// Delete hard-deletes a notification only this user receives, else dismisses it for this user.
func (m *Memory) Delete(_ context.Context, tenantID, userID string, roles []string, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.find(tenantID, userID, roles, id)
	if n == nil {
		return ErrNotFound
	}
	if isExclusiveRecipient(n, userID) {
		delete(m.notifs, id)
		return nil
	}
	if !slices.Contains(n.DismissedBy, userID) {
		n.DismissedBy = append(n.DismissedBy, userID)
	}
	return nil
}

// DeleteAll hard-deletes the user's exclusive notifications and dismisses the shared ones.
func (m *Memory) DeleteAll(_ context.Context, tenantID, userID string, roles []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if userID != "" {
		for id, n := range m.notifs {
			exclusive := !n.Global && n.UserID == userID && (len(n.UserIDs) == 0 || (len(n.UserIDs) == 1 && n.UserIDs[0] == userID))
			if exclusive && MatchesUser(n, tenantID, userID, roles) {
				delete(m.notifs, id)
			}
		}
	}
	for _, n := range m.visible(tenantID, userID, roles) {
		if !slices.Contains(n.DismissedBy, userID) {
			n.DismissedBy = append(n.DismissedBy, userID)
		}
	}
	return nil
}

// EraseAccountData implements Store.
func (m *Memory) EraseAccountData(_ context.Context, userIDs, contacts []string) error {
	erased := func(id string) bool { return slices.Contains(userIDs, id) }
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, n := range m.notifs {
		if erased(n.UserID) || (len(n.UserIDs) > 0 && !slices.ContainsFunc(n.UserIDs, func(u string) bool { return !erased(u) })) {
			delete(m.notifs, id)
			continue
		}
		n.UserIDs = slices.DeleteFunc(n.UserIDs, erased)
		n.ReadBy = slices.DeleteFunc(n.ReadBy, erased)
		n.DismissedBy = slices.DeleteFunc(n.DismissedBy, erased)
	}
	for _, s := range m.sends {
		a := &s.Audience
		if erased(a.UserID) || slices.Contains(contacts, a.Email) || slices.Contains(contacts, a.Phone) {
			a.Email, a.Phone = "", ""
		}
	}
	return nil
}

// CreateAdminNotificationSend stores an admin send job.
func (m *Memory) CreateAdminNotificationSend(_ context.Context, s *AdminNotificationSend) error {
	if s == nil {
		return errors.New("invalid send job")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.sends[s.ID]; dup {
		return errors.New("duplicate key: " + s.ID)
	}
	if s.IdempotencyKey != "" {
		for _, o := range m.sends {
			if o.IdempotencyKey == s.IdempotencyKey {
				return errors.New("duplicate key: idempotency_key")
			}
		}
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now().UTC()
	}
	s.UpdatedAt = s.CreatedAt
	c := *s
	m.sends[s.ID] = &c
	return nil
}

// GetAdminNotificationSendByID returns a send job or ErrNotFound.
func (m *Memory) GetAdminNotificationSendByID(_ context.Context, id string) (*AdminNotificationSend, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sends[id]
	if !ok || id == "" {
		return nil, ErrNotFound
	}
	c := *s
	return &c, nil
}

// GetAdminNotificationSendByIdempotencyKey returns the job with the key, or nil, nil.
func (m *Memory) GetAdminNotificationSendByIdempotencyKey(_ context.Context, key string) (*AdminNotificationSend, error) {
	if key == "" {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sends {
		if s.IdempotencyKey == key {
			c := *s
			return &c, nil
		}
	}
	return nil, nil
}

// ListAdminNotificationSends lists send jobs newest first and the total count.
func (m *Memory) ListAdminNotificationSends(_ context.Context, page, limit int) ([]AdminNotificationSend, int, error) {
	if page < 1 {
		page = 1
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]AdminNotificationSend, 0, len(m.sends))
	for _, s := range m.sends {
		all = append(all, *s)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	from := min((page-1)*limit, len(all))
	to := min(from+limit, len(all))
	return all[from:to], len(all), nil
}

// UpdateAdminNotificationSendProgress sets status and counters of a job.
func (m *Memory) UpdateAdminNotificationSendProgress(_ context.Context, id string, status AdminNotificationSendStatus, sent, failed int, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sends[id]
	if !ok {
		return nil // an update of a missing document matches nothing in MongoDB either
	}
	now := time.Now().UTC()
	s.Status, s.SentCount, s.FailedCount, s.UpdatedAt = status, sent, failed, now
	if errMsg != "" {
		s.ErrorMessage = errMsg
	}
	if status == SendStatusDone || status == SendStatusFailed {
		s.CompletedAt = &now
	}
	return nil
}

// AppendAdminAudit stores an audit record.
func (m *Memory) AppendAdminAudit(_ context.Context, rec *AdminAuditRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = append(m.audit, *rec)
	return nil
}

// ListAdminAudit returns records matching f, newest first, at most limit, and the match count.
func (m *Memory) ListAdminAudit(_ context.Context, f AdminAuditFilter, limit int64) ([]AdminAuditRecord, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AdminAuditRecord
	for _, r := range m.audit {
		if (f.ActorID != "" && r.ActorID != f.ActorID) || (f.Action != "" && r.Action != f.Action) ||
			(f.TargetID != "" && r.TargetID != f.TargetID) ||
			(f.From != nil && r.CreatedAt.Before(*f.From)) || (f.To != nil && r.CreatedAt.After(*f.To)) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	total := int64(len(out))
	if int64(len(out)) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []AdminAuditRecord{}
	}
	return out, total, nil
}

var _ Store = (*Memory)(nil)
var _ Store = (*MongoDB)(nil)

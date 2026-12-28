package main

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// memStore is the test double of Store with the same semantics.
type memStore struct {
	mu       sync.Mutex
	messages []Message
	agents   map[string]Agent // by token digest
	tickets  map[string]*Ticket
	audit    []AuditRecord

	trendsErr error // what TicketTrends fails with
}

func newMemStore() *memStore {
	return &memStore{agents: map[string]Agent{}, tickets: map[string]*Ticket{}}
}

func (m *memStore) addAgent(id, token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agents[hashToken(token)] = Agent{ID: id, Status: "available"}
}

func (m *memStore) SaveMessage(_ context.Context, msg *Message) error {
	stamp(msg)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, *msg)
	return nil
}

func (m *memStore) History(_ context.Context, channel string, limit int64) ([]Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Message
	for _, msg := range m.messages {
		if msg.Channel == channel {
			out = append(out, msg)
		}
	}
	if int64(len(out)) > limit {
		out = out[int64(len(out))-limit:]
	}
	return out, nil
}

func (m *memStore) AgentByToken(_ context.Context, token string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[hashToken(token)]
	if !ok {
		return nil, errNotFound
	}
	return &a, nil
}

func (m *memStore) ReleaseStrandedAgents(context.Context) (int64, error) { return 0, nil }

func (m *memStore) CreateTicket(_ context.Context, customerID, contextID string) (*Ticket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &Ticket{ID: newID("tkt-"), CustomerID: customerID, ContextID: contextID, Status: StatusPending, CreatedAt: time.Now().UTC()}
	m.tickets[t.ID] = t
	cp := *t
	return &cp, nil
}

func (m *memStore) Ticket(_ context.Context, id string) (*Ticket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[id]
	if !ok {
		return nil, errNotFound
	}
	cp := *t
	return &cp, nil
}

func (m *memStore) filter(keep func(*Ticket) bool, p Page) ([]Ticket, int64) {
	p = p.normalize()
	var all []Ticket
	for _, t := range m.tickets {
		if keep(t) {
			all = append(all, *t)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	start := (p.Page - 1) * p.Limit
	out := []Ticket{}
	for i := start; i < int64(len(all)) && i < start+p.Limit; i++ {
		out = append(out, all[i])
	}
	return out, int64(len(all))
}

func (m *memStore) ListTickets(_ context.Context, status, search string, p Page) ([]Ticket, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, n := m.filter(func(t *Ticket) bool {
		return (status == "" || t.Status == status) && (search == "" || strings.Contains(t.ID+t.CustomerID+t.ContextID, search))
	}, p)
	return out, n, nil
}

func (m *memStore) CustomerTickets(_ context.Context, customerID string, p Page) ([]Ticket, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, n := m.filter(func(t *Ticket) bool { return t.CustomerID == customerID }, p)
	return out, n, nil
}

func (m *memStore) AcceptTicket(_ context.Context, id, reviewerID string) (*Ticket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[id]
	if !ok {
		return nil, errNotFound
	}
	if t.Status != StatusPending {
		return nil, errNotPending
	}
	t.Status, t.AssignedAgentID, t.AssignedReviewer = StatusAssigned, reviewerID, reviewerID
	cp := *t
	return &cp, nil
}

func (m *memStore) ResolveTicket(_ context.Context, id, note, reviewerID string, ownOnly bool) (*Ticket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[id]
	if !ok {
		return nil, errNotFound
	}
	if t.Status == StatusResolved {
		return nil, errAlreadyDone
	}
	if ownOnly && t.AssignedReviewer != reviewerID {
		return nil, errNotOwn
	}
	now := time.Now().UTC()
	t.Status, t.ResolutionNote, t.ResolvedBy, t.ResolvedAt = StatusResolved, note, reviewerID, &now
	cp := *t
	return &cp, nil
}

func (m *memStore) TransferTicket(_ context.Context, id, reviewerID string) (*Ticket, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[id]
	if !ok {
		return nil, "", errNotFound
	}
	if t.Status == StatusResolved {
		return nil, "", errAlreadyDone
	}
	if t.AssignedReviewer == reviewerID {
		return nil, "", errSameOwner
	}
	previous := t.AssignedAgentID
	t.Status, t.AssignedAgentID, t.AssignedReviewer = StatusAssigned, reviewerID, reviewerID
	cp := *t
	return &cp, previous, nil
}

func (m *memStore) TicketCounts(context.Context) (int64, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var open, assigned int64
	for _, t := range m.tickets {
		switch t.Status {
		case StatusPending:
			open++
		case StatusAssigned:
			assigned++
		}
	}
	return open, assigned, nil
}

func (m *memStore) TicketTrends(context.Context, time.Time) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.trendsErr != nil {
		return nil, m.trendsErr
	}
	return map[string]int64{"tickets_7d": int64(len(m.tickets))}, nil
}

func (m *memStore) AppendAudit(_ context.Context, r *AuditRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = append(m.audit, *r)
	return nil
}

func (m *memStore) ListAudit(_ context.Context, f AuditFilter, limit int64) ([]AuditRecord, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []AuditRecord{}
	for _, r := range m.audit {
		if (len(f.ActorIDs) == 0 || slices.Contains(f.ActorIDs, r.ActorID)) && (f.Action == "" || r.Action == f.Action) && (f.TargetID == "" || r.TargetID == f.TargetID) {
			out = append(out, r)
		}
	}
	total := int64(len(out))
	if int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, total, nil
}

func (m *memStore) ofAccount(userIDs []string) func(Message) bool {
	return func(msg Message) bool {
		if slices.Contains(userIDs, msg.SenderID) {
			return true
		}
		id, ok := strings.CutPrefix(msg.Channel, "ticket:")
		t := m.tickets[id]
		return ok && t != nil && slices.Contains(userIDs, t.CustomerID)
	}
}

func (m *memStore) AccountAttachmentKeys(_ context.Context, userIDs []string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mine := m.ofAccount(userIDs)
	var keys []string
	for _, msg := range m.messages {
		if msg.AttachmentKey != "" && mine(msg) {
			keys = append(keys, msg.AttachmentKey)
		}
	}
	return keys, nil
}

func (m *memStore) EraseAccountData(_ context.Context, userIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = slices.DeleteFunc(m.messages, m.ofAccount(userIDs))
	for id, t := range m.tickets {
		if slices.Contains(userIDs, t.CustomerID) {
			delete(m.tickets, id)
		}
	}
	return nil
}

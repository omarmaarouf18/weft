package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Errors the store returns for expected outcomes.
var (
	errNotFound    = errors.New("not found")
	errAlreadyDone = errors.New("ticket already in a final or taken state")
	errNotPending  = errors.New("ticket is not pending")
	errNotOwn      = errors.New("ticket is not assigned to this reviewer")
	errSameOwner   = errors.New("ticket is already assigned to this reviewer")
)

// Store is the persistence the handlers need. Collections and field names
// match saas-core, so the service runs against the existing database.
type Store interface {
	SaveMessage(ctx context.Context, m *Message) error
	History(ctx context.Context, channel string, limit int64) ([]Message, error)
	AgentByToken(ctx context.Context, token string) (*Agent, error)
	ReleaseStrandedAgents(ctx context.Context) (int64, error)
	CreateTicket(ctx context.Context, customerID, contextID string) (*Ticket, error)
	Ticket(ctx context.Context, id string) (*Ticket, error)
	ListTickets(ctx context.Context, status, search string, p Page) ([]Ticket, int64, error)
	CustomerTickets(ctx context.Context, customerID string, p Page) ([]Ticket, int64, error)
	AcceptTicket(ctx context.Context, id, reviewerID string) (*Ticket, error)
	// ResolveTicket resolves a ticket. With ownOnly it answers errNotOwn for
	// one that is not assigned to reviewerID.
	ResolveTicket(ctx context.Context, id, note, reviewerID string, ownOnly bool) (*Ticket, error)
	// TransferTicket assigns an unresolved ticket, accepted or not, to
	// reviewerID. It also returns who had it before, "" when nobody did.
	TransferTicket(ctx context.Context, id, reviewerID string) (t *Ticket, previous string, err error)
	TicketCounts(ctx context.Context) (open, assigned int64, err error)
	// TicketTrends compares the last seven days with the seven before them.
	TicketTrends(ctx context.Context, now time.Time) (map[string]int64, error)
	AppendAudit(ctx context.Context, r *AuditRecord) error
	ListAudit(ctx context.Context, f AuditFilter, limit int64) ([]AuditRecord, int64, error)
	// AccountAttachmentKeys returns the storage keys EraseAccountData is about
	// to orphan; delete those files first.
	AccountAttachmentKeys(ctx context.Context, userIDs []string) ([]string, error)
	// EraseAccountData deletes what the users wrote anywhere, and their
	// support tickets with both sides of the conversation.
	EraseAccountData(ctx context.Context, userIDs []string) error
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newID(prefix string) string {
	id, err := jwt.NewUUID()
	if err != nil {
		id = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return prefix + id
}

// MongoStore implements Store on MongoDB.
type MongoStore struct {
	messages, agents, tickets, audit *mongo.Collection
}

// NewMongoStore ensures the indexes and returns the store.
func NewMongoStore(ctx context.Context, db *mongo.Database) (*MongoStore, error) {
	s := &MongoStore{
		messages: db.Collection("messages"),
		agents:   db.Collection("support_agents"),
		tickets:  db.Collection("complaint_tickets"),
		audit:    db.Collection("admin_audit"),
	}
	idx := map[*mongo.Collection][]mongo.IndexModel{
		s.messages: {{Keys: bson.D{{Key: "channel", Value: 1}, {Key: "timestamp", Value: 1}}}},
		s.agents: {
			{Keys: bson.D{{Key: "status", Value: 1}}},
			{Keys: bson.D{{Key: "token", Value: 1}}, Options: options.Index().SetUnique(true)},
		},
		s.tickets: {
			{Keys: bson.D{{Key: "customer_id", Value: 1}}},
			{Keys: bson.D{{Key: "assigned_agent_id", Value: 1}}},
		},
		s.audit: {
			{Keys: bson.D{{Key: "created_at", Value: -1}}},
			{Keys: bson.D{{Key: "actor_id", Value: 1}, {Key: "created_at", Value: -1}}},
			{Keys: bson.D{{Key: "target_id", Value: 1}, {Key: "created_at", Value: -1}}},
		},
	}
	for c, models := range idx {
		if _, err := c.Indexes().CreateMany(ctx, models); err != nil {
			return nil, fmt.Errorf("store: indexes on %s: %w", c.Name(), err)
		}
	}
	return s, nil
}

// messageDoc is the stored form: the timestamp field is named "timestamp".
type messageDoc struct {
	ID             string    `bson:"_id"`
	Channel        string    `bson:"channel"`
	SenderID       string    `bson:"sender_id"`
	SenderUsername string    `bson:"sender_username"`
	Content        string    `bson:"content"`
	Type           string    `bson:"type"`
	AttachmentKey  string    `bson:"attachment_key,omitempty"`
	AttachmentURL  string    `bson:"attachment_url,omitempty"`
	AttachmentName string    `bson:"attachment_name,omitempty"`
	AttachmentType string    `bson:"attachment_type,omitempty"`
	AttachmentSize int64     `bson:"attachment_size,omitempty"`
	Timestamp      time.Time `bson:"timestamp"`
}

// stamp assigns the id and time a message is stored with.
func stamp(m *Message) {
	if m.ID == "" {
		m.ID = newID("msg-")
	}
	if m.CreatedAt == nil || m.CreatedAt.IsZero() {
		now := time.Now().UTC()
		m.CreatedAt = &now
	}
}

func (s *MongoStore) SaveMessage(ctx context.Context, m *Message) error {
	stamp(m)
	_, err := s.messages.InsertOne(ctx, messageDoc{
		ID: m.ID, Channel: m.Channel, SenderID: m.SenderID, SenderUsername: m.SenderUsername,
		Content: m.Content, Type: m.Type, AttachmentKey: m.AttachmentKey, AttachmentURL: m.AttachmentURL,
		AttachmentName: m.AttachmentName, AttachmentType: m.AttachmentType, AttachmentSize: m.AttachmentSize,
		Timestamp: *m.CreatedAt,
	})
	return err
}

// History returns the newest limit messages, oldest first.
func (s *MongoStore) History(ctx context.Context, channel string, limit int64) ([]Message, error) {
	cur, err := s.messages.Find(ctx, bson.M{"channel": channel},
		options.Find().SetSort(bson.D{{Key: "timestamp", Value: -1}}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	var docs []messageDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := make([]Message, len(docs))
	for i, d := range docs {
		t := d.Timestamp
		out[len(docs)-1-i] = Message{
			ID: d.ID, Channel: d.Channel, SenderID: d.SenderID, SenderUsername: d.SenderUsername,
			Content: d.Content, Type: d.Type, AttachmentKey: d.AttachmentKey, AttachmentURL: d.AttachmentURL,
			AttachmentName: d.AttachmentName, AttachmentType: d.AttachmentType, AttachmentSize: d.AttachmentSize,
			CreatedAt: &t,
		}
	}
	return out, nil
}

// AgentByToken looks agents up by the token digest. Rows written before the
// digest migration hold the plaintext token, so it falls back to that once.
func (s *MongoStore) AgentByToken(ctx context.Context, token string) (*Agent, error) {
	var a Agent
	err := s.agents.FindOne(ctx, bson.M{"token": hashToken(token)}).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = s.agents.FindOne(ctx, bson.M{"token": token}).Decode(&a)
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errNotFound
	}
	return &a, err
}

// ReleaseStrandedAgents frees agents left "busy" on a missing or finished
// ticket by an unclean shutdown.
func (s *MongoStore) ReleaseStrandedAgents(ctx context.Context) (int64, error) {
	cur, err := s.agents.Find(ctx, bson.M{"status": "busy"})
	if err != nil {
		return 0, err
	}
	var busy []Agent
	if err := cur.All(ctx, &busy); err != nil {
		return 0, err
	}
	var n int64
	for _, a := range busy {
		stranded := a.CurrentTicketID == ""
		if !stranded {
			t, err := s.Ticket(ctx, a.CurrentTicketID)
			stranded = errors.Is(err, errNotFound) || (err == nil && (t.Status == StatusResolved || t.Status == "closed"))
		}
		if !stranded {
			continue
		}
		res, err := s.agents.UpdateOne(ctx, bson.M{"_id": a.ID, "status": "busy", "current_ticket_id": a.CurrentTicketID},
			bson.M{"$set": bson.M{"status": "available", "current_ticket_id": ""}})
		if err == nil && res.ModifiedCount > 0 {
			n++
		}
	}
	return n, nil
}

func (s *MongoStore) CreateTicket(ctx context.Context, customerID, contextID string) (*Ticket, error) {
	t := &Ticket{ID: newID("tkt-"), CustomerID: customerID, ContextID: contextID, Status: StatusPending, CreatedAt: time.Now().UTC()}
	if _, err := s.tickets.InsertOne(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *MongoStore) Ticket(ctx context.Context, id string) (*Ticket, error) {
	var t Ticket
	err := s.tickets.FindOne(ctx, bson.M{"_id": id}).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errNotFound
	}
	return &t, err
}

func (s *MongoStore) page(ctx context.Context, filter bson.M, p Page) ([]Ticket, int64, error) {
	p = p.normalize()
	total, err := s.tickets.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	cur, err := s.tickets.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).SetSkip((p.Page-1)*p.Limit).SetLimit(p.Limit))
	if err != nil {
		return nil, 0, err
	}
	out := []Ticket{}
	if err := cur.All(ctx, &out); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (s *MongoStore) ListTickets(ctx context.Context, status, search string, p Page) ([]Ticket, int64, error) {
	filter := bson.M{}
	if status != "" {
		filter["status"] = status
	}
	if search != "" {
		rx := bson.M{"$regex": regexp.QuoteMeta(search), "$options": "i"}
		filter["$or"] = bson.A{
			bson.M{"_id": rx}, bson.M{"customer_id": rx}, bson.M{"context_id": rx},
			bson.M{"subject": rx}, bson.M{"assigned_agent_id": rx},
		}
	}
	return s.page(ctx, filter, p)
}

func (s *MongoStore) CustomerTickets(ctx context.Context, customerID string, p Page) ([]Ticket, int64, error) {
	return s.page(ctx, bson.M{"customer_id": customerID}, p)
}

// transition applies update to a ticket matching cond (compare-and-swap) and
// explains a miss: not found, or the state that blocked it.
func (s *MongoStore) transition(ctx context.Context, id string, cond, update bson.M, blocked error) (*Ticket, error) {
	return s.updateTicket(ctx, id, cond, update, options.After, blocked)
}

// updateTicket applies update if ticket id meets cond, and returns the ticket
// as it was before or after. A ticket that does not meet cond gives blocked.
func (s *MongoStore) updateTicket(ctx context.Context, id string, cond, update bson.M, returned options.ReturnDocument, blocked error) (*Ticket, error) {
	cond["_id"] = id
	var t Ticket
	err := s.tickets.FindOneAndUpdate(ctx, cond, update, options.FindOneAndUpdate().SetReturnDocument(returned)).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		if _, gerr := s.Ticket(ctx, id); gerr != nil {
			return nil, gerr
		}
		return nil, blocked
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *MongoStore) AcceptTicket(ctx context.Context, id, reviewerID string) (*Ticket, error) {
	now := time.Now().UTC()
	return s.transition(ctx, id, bson.M{"status": StatusPending},
		bson.M{"$set": bson.M{"status": StatusAssigned, "assigned_agent_id": reviewerID, "assigned_reviewer": reviewerID, "updated_at": now}},
		errNotPending)
}

func (s *MongoStore) ResolveTicket(ctx context.Context, id, note, reviewerID string, ownOnly bool) (*Ticket, error) {
	now := time.Now().UTC()
	cond := bson.M{"status": bson.M{"$ne": StatusResolved}}
	if ownOnly {
		cond["assigned_reviewer"] = reviewerID
	}
	t, err := s.transition(ctx, id, cond,
		bson.M{"$set": bson.M{"status": StatusResolved, "resolution_note": note, "resolved_by": reviewerID, "resolved_at": now, "updated_at": now}},
		errAlreadyDone)
	if ownOnly && errors.Is(err, errAlreadyDone) {
		// The miss has two causes: resolved, or someone else's ticket.
		if cur, gerr := s.Ticket(ctx, id); gerr == nil && cur.Status != StatusResolved {
			return nil, errNotOwn
		}
	}
	if err == nil {
		s.releaseAgent(ctx, t.AssignedAgentID, id)
	}
	return t, err
}

func (s *MongoStore) TransferTicket(ctx context.Context, id, reviewerID string) (*Ticket, string, error) {
	now := time.Now().UTC()
	t, err := s.updateTicket(ctx, id,
		bson.M{"status": bson.M{"$ne": StatusResolved}, "assigned_reviewer": bson.M{"$ne": reviewerID}},
		bson.M{"$set": bson.M{"status": StatusAssigned, "assigned_agent_id": reviewerID, "assigned_reviewer": reviewerID, "updated_at": now}},
		options.Before, errSameOwner)
	if errors.Is(err, errSameOwner) {
		// The miss has two causes: already theirs, or resolved.
		if cur, gerr := s.Ticket(ctx, id); gerr == nil && cur.Status == StatusResolved {
			return nil, "", errAlreadyDone
		}
	}
	if err != nil {
		return nil, "", err
	}
	previous := t.AssignedAgentID
	s.releaseAgent(ctx, previous, t.ID)
	t.Status, t.AssignedAgentID, t.AssignedReviewer, t.UpdatedAt = StatusAssigned, reviewerID, reviewerID, now
	return t, previous, nil
}

// releaseAgent frees a support agent who was busy with ticketID. A reviewer
// has no agent record, so for them it does nothing.
func (s *MongoStore) releaseAgent(ctx context.Context, agentID, ticketID string) {
	if agentID == "" {
		return
	}
	_, _ = s.agents.UpdateOne(ctx, bson.M{"_id": agentID, "current_ticket_id": ticketID},
		bson.M{"$set": bson.M{"status": "available", "current_ticket_id": ""}})
}

func (s *MongoStore) TicketCounts(ctx context.Context) (int64, int64, error) {
	open, err := s.tickets.CountDocuments(ctx, bson.M{"status": bson.M{"$in": bson.A{StatusPending, "open"}}})
	if err != nil {
		return 0, 0, err
	}
	assigned, err := s.tickets.CountDocuments(ctx, bson.M{"status": StatusAssigned})
	return open, assigned, err
}

// TicketTrends counts the tickets opened and resolved in the last seven days
// and in the seven before, with the average minutes until they were resolved,
// and says how long the oldest ticket has waited for someone to take it. A
// time that does not exist, such as the average of no tickets, is left out.
func (s *MongoStore) TicketTrends(ctx context.Context, now time.Time) (map[string]int64, error) {
	stats := map[string]int64{}
	for name, end := range map[string]time.Time{"7d": now, "prev_7d": now.AddDate(0, 0, -7)} {
		period := bson.M{"$gte": end.AddDate(0, 0, -7), "$lt": end}
		opened, err := s.tickets.CountDocuments(ctx, bson.M{"created_at": period})
		if err != nil {
			return nil, err
		}
		cur, err := s.tickets.Aggregate(ctx, bson.A{
			bson.M{"$match": bson.M{"status": StatusResolved, "resolved_at": period}},
			bson.M{"$group": bson.M{"_id": nil, "n": bson.M{"$sum": 1}, "ms": bson.M{"$avg": bson.M{"$subtract": bson.A{"$resolved_at", "$created_at"}}}}},
		})
		if err != nil {
			return nil, err
		}
		var rows []struct {
			N  int64   `bson:"n"`
			Ms float64 `bson:"ms"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return nil, err
		}
		stats["tickets_"+name], stats["resolved_"+name] = opened, 0
		if len(rows) > 0 {
			stats["resolved_"+name], stats["resolve_minutes_"+name] = rows[0].N, int64(rows[0].Ms/60000)
		}
	}
	var oldest Ticket
	err := s.tickets.FindOne(ctx, bson.M{"status": bson.M{"$in": bson.A{StatusPending, "open"}}},
		options.FindOne().SetSort(bson.M{"created_at": 1})).Decode(&oldest)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return stats, nil
	}
	if err != nil {
		return nil, err
	}
	stats["oldest_waiting_minutes"] = int64(now.Sub(oldest.CreatedAt).Minutes())
	return stats, nil
}

func (s *MongoStore) AppendAudit(ctx context.Context, r *AuditRecord) error {
	_, err := s.audit.InsertOne(ctx, r)
	return err
}

func (s *MongoStore) ListAudit(ctx context.Context, f AuditFilter, limit int64) ([]AuditRecord, int64, error) {
	filter := bson.M{}
	if len(f.ActorIDs) > 0 {
		filter["actor_id"] = bson.M{"$in": f.ActorIDs}
	}
	for k, v := range map[string]string{"action": f.Action, "target_id": f.TargetID} {
		if v != "" {
			filter[k] = v
		}
	}
	if f.From != nil || f.To != nil {
		rng := bson.M{}
		if f.From != nil {
			rng["$gte"] = *f.From
		}
		if f.To != nil {
			rng["$lte"] = *f.To
		}
		filter["created_at"] = rng
	}
	total, err := s.audit.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	cur, err := s.audit.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(limit))
	if err != nil {
		return nil, 0, err
	}
	out := []AuditRecord{}
	if err := cur.All(ctx, &out); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// accountMessages matches what the users wrote anywhere, and both sides of
// their support tickets (the replies are about them).
func (s *MongoStore) accountMessages(ctx context.Context, userIDs []string) (bson.M, error) {
	in := bson.M{"$in": userIDs}
	var tickets []string
	if err := s.tickets.Distinct(ctx, "_id", bson.M{"customer_id": in}).Decode(&tickets); err != nil {
		return nil, fmt.Errorf("account tickets: %w", err)
	}
	channels := make([]string, len(tickets))
	for i, id := range tickets {
		channels[i] = "ticket:" + id
	}
	return bson.M{"$or": bson.A{bson.M{"sender_id": in}, bson.M{"channel": bson.M{"$in": channels}}}}, nil
}

func (s *MongoStore) AccountAttachmentKeys(ctx context.Context, userIDs []string) ([]string, error) {
	filter, err := s.accountMessages(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	filter["attachment_key"] = bson.M{"$gt": ""}
	var keys []string
	if err := s.messages.Distinct(ctx, "attachment_key", filter).Decode(&keys); err != nil {
		return nil, fmt.Errorf("account attachments: %w", err)
	}
	return keys, nil
}

// EraseAccountData deletes messages before tickets: the tickets say which
// channels to empty, so a failed erase can be repeated.
func (s *MongoStore) EraseAccountData(ctx context.Context, userIDs []string) error {
	filter, err := s.accountMessages(ctx, userIDs)
	if err != nil {
		return err
	}
	if _, err := s.messages.DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("erase account messages: %w", err)
	}
	if _, err := s.tickets.DeleteMany(ctx, bson.M{"customer_id": bson.M{"$in": userIDs}}); err != nil {
		return fmt.Errorf("erase account tickets: %w", err)
	}
	return nil
}

package main

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var errNotFound = errors.New("not found")

// Notification is one inbox item.
type Notification struct {
	ID        string            `json:"id" bson:"_id"`
	UserID    string            `json:"-" bson:"user_id"`
	Title     string            `json:"title" bson:"title"`
	Body      string            `json:"body,omitempty" bson:"body,omitempty"`
	Data      map[string]string `json:"data,omitempty" bson:"data,omitempty"`
	Read      bool              `json:"read" bson:"read"`
	CreatedAt time.Time         `json:"created_at" bson:"created_at"`
}

// Store persists notifications.
type Store interface {
	// Insert stores n. If n.ID is stored already (a redelivered message),
	// nothing is written and n becomes the stored item.
	Insert(ctx context.Context, n *Notification) error
	// List returns the newest items first, older than the item `before`
	// when it is set.
	List(ctx context.Context, userID, before string, limit int) ([]*Notification, error)
	Unread(ctx context.Context, userID string) (int64, error)
	MarkRead(ctx context.Context, userID, id string) error
	MarkAllRead(ctx context.Context, userID string) error
}

// MongoStore keeps notifications for 90 days.
type MongoStore struct{ c *mongo.Collection }

// NewMongoStore ensures the indexes.
func NewMongoStore(ctx context.Context, db *mongo.Database) (*MongoStore, error) {
	c := db.Collection("notifications")
	_, err := c.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}},
		{Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "read", Value: 1}}},
		{Keys: bson.D{{Key: "created_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(90 * 24 * 3600)},
	})
	if err != nil {
		return nil, err
	}
	return &MongoStore{c: c}, nil
}

func (m *MongoStore) Insert(ctx context.Context, n *Notification) error {
	_, err := m.c.InsertOne(ctx, n)
	if !mongo.IsDuplicateKeyError(err) { // _id is the only unique index
		return err
	}
	var stored Notification
	if err := m.c.FindOne(ctx, bson.M{"_id": n.ID}).Decode(&stored); err != nil {
		return err
	}
	*n = stored
	return nil
}

func (m *MongoStore) List(ctx context.Context, userID, before string, limit int) ([]*Notification, error) {
	filter := bson.M{"user_id": userID}
	if before != "" {
		var ref Notification
		if err := m.c.FindOne(ctx, bson.M{"_id": before, "user_id": userID}).Decode(&ref); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				return nil, nil
			}
			return nil, err
		}
		filter["$or"] = bson.A{
			bson.M{"created_at": bson.M{"$lt": ref.CreatedAt}},
			bson.M{"created_at": ref.CreatedAt, "_id": bson.M{"$lt": ref.ID}},
		}
	}
	cur, err := m.c.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	var out []*Notification
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MongoStore) Unread(ctx context.Context, userID string) (int64, error) {
	return m.c.CountDocuments(ctx, bson.M{"user_id": userID, "read": false})
}

func (m *MongoStore) MarkRead(ctx context.Context, userID, id string) error {
	res, err := m.c.UpdateOne(ctx, bson.M{"_id": id, "user_id": userID}, bson.M{"$set": bson.M{"read": true}})
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return errNotFound
	}
	return nil
}

func (m *MongoStore) MarkAllRead(ctx context.Context, userID string) error {
	_, err := m.c.UpdateMany(ctx, bson.M{"user_id": userID, "read": false}, bson.M{"$set": bson.M{"read": true}})
	return err
}

// MemoryStore is the dev store.
type MemoryStore struct {
	mu    sync.Mutex
	items []*Notification
}

// NewMemoryStore builds an empty store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{} }

func (s *MemoryStore) Insert(_ context.Context, n *Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == n.ID {
			*n = *it
			return nil
		}
	}
	cp := *n
	s.items = append(s.items, &cp)
	return nil
}

func (s *MemoryStore) List(_ context.Context, userID, before string, limit int) ([]*Notification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var mine []*Notification
	for _, n := range s.items {
		if n.UserID == userID {
			mine = append(mine, n)
		}
	}
	sort.SliceStable(mine, func(i, j int) bool {
		if mine[i].CreatedAt.Equal(mine[j].CreatedAt) {
			return mine[i].ID > mine[j].ID
		}
		return mine[i].CreatedAt.After(mine[j].CreatedAt)
	})
	start := 0
	if before != "" {
		start = len(mine)
		for i, n := range mine {
			if n.ID == before {
				start = i + 1
				break
			}
		}
	}
	var out []*Notification
	for i := start; i < len(mine) && len(out) < limit; i++ {
		cp := *mine[i]
		out = append(out, &cp)
	}
	return out, nil
}

func (s *MemoryStore) Unread(_ context.Context, userID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, it := range s.items {
		if it.UserID == userID && !it.Read {
			n++
		}
	}
	return n, nil
}

func (s *MemoryStore) MarkRead(_ context.Context, userID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == id && it.UserID == userID {
			it.Read = true
			return nil
		}
	}
	return errNotFound
}

func (s *MemoryStore) MarkAllRead(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.UserID == userID {
			it.Read = true
		}
	}
	return nil
}

package store

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Open connects to MongoDB itself and returns a store on database dbName:
// for the ops commands and for tests, which have no kit-managed connection.
// The service uses NewMongoDB on the kit's database instead. The store owns
// the connection: Close releases it. SEED_DEMO_DATA=true seeds the demo data.
func Open(ctx context.Context, uri, dbName string) (*MongoDB, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, fmt.Errorf("store: mongo connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("store: mongo ping: %w", err)
	}
	s, err := NewMongoDB(ctx, client.Database(dbName), os.Getenv("SEED_DEMO_DATA") == "true")
	if err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	return s, nil
}

// Close disconnects a store made by Open. Do not call it on a store made by
// NewMongoDB: the kit closes that connection.
func (s *MongoDB) Close(ctx context.Context) error { return s.client.Disconnect(ctx) }

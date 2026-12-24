// Package mongo is the MongoDB driver for weft services: it connects at
// start-up, reports readiness, disconnects at shutdown and hands the
// service its database.
//
//	db := mongo.New(mongo.Required())
//	service.Main("orders", func(s *service.Service) error {
//	    orders := db.Database().Collection("orders")
//	    ...
//	}, service.With(db))
//
// MongoDB is a database, not a kit capability: the driver provides none of
// bus, kv, pubsub or ratelimit. Services keep their queries in their own
// store types.
//
// Environment: MONGO_URI, MONGO_DATABASE (default: the service name with
// "-" replaced by "_"). Outside dev the connection must use TLS (tls=true
// or mongodb+srv://) unless MONGO_ALLOW_PLAINTEXT=true accepts a network you
// trust.
package mongo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/redact"
	"github.com/omarmaarouf18/weft/kit/service"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// Driver connects a service to MongoDB. Build it with New.
type Driver struct {
	required bool
	database string // fixed with Database; otherwise MONGO_DATABASE or the service name
	uri      string
	dbName   string
	client   *gomongo.Client
	db       *gomongo.Database
}

// Option configures New.
type Option func(*Driver)

// Required makes MONGO_URI mandatory outside dev. Without it an
// unconfigured driver does nothing and Database returns nil.
func Required() Option { return func(d *Driver) { d.required = true } }

// Database fixes the database name instead of reading MONGO_DATABASE.
func Database(name string) Option { return func(d *Driver) { d.database = name } }

// New returns a MongoDB driver.
func New(opts ...Option) *Driver {
	d := &Driver{}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Name implements service.Driver.
func (d *Driver) Name() string { return "mongo" }

// Provides implements service.Provider: mongo provides none of the kit's
// capabilities (bus, kv, pubsub, ratelimit).
func (d *Driver) Provides() []string { return nil }

// Configure implements service.Driver.
func (d *Driver) Configure(env *config.Env, cfg service.Config) {
	d.uri = env.String("MONGO_URI", "")
	d.dbName = d.database
	if d.dbName == "" {
		d.dbName = env.String("MONGO_DATABASE", strings.ReplaceAll(cfg.Name, "-", "_"))
	}
	if d.required && !cfg.Dev && d.uri == "" {
		env.Check(errors.New("config: MONGO_URI is required outside dev"))
	}
	if allow := env.Bool("MONGO_ALLOW_PLAINTEXT", false); !cfg.Dev && !allow && d.uri != "" && !encrypted(d.uri) {
		env.Check(errors.New("config: MONGO_URI must use TLS (tls=true, or mongodb+srv://) outside dev; set MONGO_ALLOW_PLAINTEXT=true only for a network you trust"))
	}
}

// encrypted reports whether uri asks for TLS: tls=true (or its old name
// ssl), which mongodb+srv:// turns on by itself. It only reads the text, so
// -check-env needs no DNS lookup.
func encrypted(uri string) bool {
	_, query, _ := strings.Cut(uri, "?")
	on := strings.HasPrefix(strings.ToLower(uri), "mongodb+srv://")
	for _, kv := range strings.FieldsFunc(query, func(r rune) bool { return r == '&' || r == ';' }) {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "tls") || strings.EqualFold(k, "ssl") {
			on = strings.EqualFold(v, "true")
		}
	}
	return on
}

// Open implements service.Driver.
func (d *Driver) Open(ctx context.Context, s *service.Service) error {
	if d.uri == "" {
		s.Log.Info("mongo: not configured (MONGO_URI unset); driver idle")
		return nil
	}
	client, db, err := Connect(ctx, d.uri, d.dbName)
	if err != nil {
		return err
	}
	d.client, d.db = client, db
	s.Health.Add("mongo", func(ctx context.Context) error { return client.Ping(ctx, readpref.Primary()) })
	s.OnShutdown(func(ctx context.Context) error { return client.Disconnect(ctx) })
	s.Log.Info("mongo connected", slog.String("database", d.dbName))
	return nil
}

// Database is the service's database: nil before start-up and when MongoDB
// is not configured (allowed in dev without Required).
func (d *Driver) Database() *gomongo.Database { return d.db }

// Client is the connected client (transactions, other databases).
func (d *Driver) Client() *gomongo.Client { return d.client }

// Connect opens a client for uri, pings the primary (10 s bound) and
// returns the named database. Errors never contain the raw URI.
func Connect(ctx context.Context, uri, database string) (*gomongo.Client, *gomongo.Database, error) {
	if uri == "" || database == "" {
		return nil, nil, errors.New("mongo: uri and database are required")
	}
	opts := options.Client().ApplyURI(uri).
		SetServerSelectionTimeout(10 * time.Second).
		SetConnectTimeout(10 * time.Second)
	client, err := gomongo.Connect(opts)
	if err != nil {
		return nil, nil, fmt.Errorf("mongo: connect %s: %w", redact.RedactURI(uri), err)
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pctx, readpref.Primary()); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, nil, fmt.Errorf("mongo: ping %s: %w", redact.RedactURI(uri), err)
	}
	return client, client.Database(database), nil
}

// IsDuplicateKey reports a unique-index violation.
func IsDuplicateKey(err error) bool { return gomongo.IsDuplicateKeyError(err) }

// IsNotFound reports an empty single-document result.
func IsNotFound(err error) bool { return errors.Is(err, gomongo.ErrNoDocuments) }

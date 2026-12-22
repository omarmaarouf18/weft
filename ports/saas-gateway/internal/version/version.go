// Package version holds the client app version policy the gateway enforces:
// the latest and the minimum supported app version, whether the minimum is
// enforced, and where to download an update.
package version

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// CollectionName is the MongoDB collection of the policy (one document, _id "global").
const CollectionName = "platform_versions"

// PlatformVersions is the policy document.
type PlatformVersions struct {
	ID                      string    `bson:"_id" json:"id"`
	LatestVersion           string    `bson:"latest_version" json:"latest_version"`
	MinimumSupportedVersion string    `bson:"minimum_supported_version" json:"minimum_supported_version"`
	EnforceMinimumVersion   bool      `bson:"enforce_minimum_version" json:"enforce_minimum_version"`
	DownloadURL             string    `bson:"download_url" json:"download_url"`
	Revision                int64     `bson:"revision" json:"revision"`
	UpdatedAt               time.Time `bson:"updated_at" json:"updated_at"`
}

// DefaultVersions is the policy seeded when none exists: nothing enforced
// (the rollout grace period).
func DefaultVersions() PlatformVersions {
	return PlatformVersions{
		ID:                      "global",
		LatestVersion:           "1.0.0",
		MinimumSupportedVersion: "1.0.0",
		EnforceMinimumVersion:   false,
		DownloadURL:             "https://github.com/omarmaarouf18/quick-delivery-mobile/releases/latest/download/app-release.apk",
		UpdatedAt:               time.Now().UTC(),
	}
}

// Store persists the policy in MongoDB, or keeps it in memory (tests and dev
// without MongoDB), and caches it.
type Store struct {
	mu      sync.RWMutex
	cached  PlatformVersions
	fetched time.Time
	ttl     time.Duration
	coll    *mongo.Collection // nil: in memory
}

// NewMemory returns an in-memory store with the default policy.
func NewMemory() *Store { return &Store{cached: DefaultVersions()} }

// NewMongo returns a MongoDB-backed store and seeds the default policy when
// none exists, so an unreachable database stops startup instead of leaving a
// gateway that silently enforces nothing. ttl is how long a read stays valid
// before the next request reads MongoDB again; 0 reads on every request, as
// the original gateway did.
func NewMongo(ctx context.Context, db *mongo.Database, ttl time.Duration) (*Store, error) {
	s := &Store{cached: DefaultVersions(), coll: db.Collection(CollectionName), ttl: ttl}
	var existing PlatformVersions
	err := s.coll.FindOne(ctx, bson.M{"_id": "global"}).Decode(&existing)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		initial := DefaultVersions()
		if _, err := s.coll.InsertOne(ctx, initial); err != nil {
			return nil, fmt.Errorf("version store: seed %s: %w", CollectionName, err)
		}
		s.cached = initial
	case err != nil:
		return nil, fmt.Errorf("version store: read %s: %w", CollectionName, err)
	default:
		s.cached = existing
	}
	s.fetched = time.Now()
	return s, nil
}

// GetConfig returns the active policy. When MongoDB cannot be read it returns
// the last policy it saw and no error: the version gate is an availability
// policy and must not take the API down with the database (the original
// gateway made the same choice).
func (s *Store) GetConfig(ctx context.Context) (PlatformVersions, error) {
	if s.coll == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.cached, nil
	}
	s.mu.RLock()
	if s.ttl > 0 && time.Since(s.fetched) < s.ttl {
		c := s.cached
		s.mu.RUnlock()
		return c, nil
	}
	s.mu.RUnlock()

	var c PlatformVersions
	if err := s.coll.FindOne(ctx, bson.M{"_id": "global"}).Decode(&c); err != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.cached, nil
	}
	s.mu.Lock()
	s.cached, s.fetched = c, time.Now()
	s.mu.Unlock()
	return c, nil
}

// allowedDownloadHosts are the only hosts an app download URL may point at.
var allowedDownloadHosts = map[string]struct{}{"github.com": {}, "play.google.com": {}}

// ValidateDownloadURL requires an https URL on github.com or play.google.com.
// Without it a policy update could point the in-app update prompt at an
// arbitrary APK host.
func ValidateDownloadURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("invalid download_url: must be an https URL on github.com or play.google.com")
	}
	if _, ok := allowedDownloadHosts[strings.ToLower(u.Hostname())]; !ok {
		return fmt.Errorf("invalid download_url: host %q is not allowed (must be github.com or play.google.com)", strings.ToLower(u.Hostname()))
	}
	return nil
}

// ErrPersist marks an UpdateConfig failure to write MongoDB. The new policy is
// then not cached either: callers answer 503, never "saved".
var ErrPersist = errors.New("failed to persist version config")

// UpdateConfig validates and stores a new policy and bumps its revision.
func (s *Store) UpdateConfig(ctx context.Context, n PlatformVersions) (PlatformVersions, error) {
	n.ID = "global"
	n.UpdatedAt = time.Now().UTC()
	if _, err := ParseSemVer(n.LatestVersion); err != nil {
		return PlatformVersions{}, fmt.Errorf("invalid latest_version: %w", err)
	}
	if _, err := ParseSemVer(n.MinimumSupportedVersion); err != nil {
		return PlatformVersions{}, fmt.Errorf("invalid minimum_supported_version: %w", err)
	}
	if err := ValidateDownloadURL(n.DownloadURL); err != nil {
		return PlatformVersions{}, err
	}
	if s.coll != nil {
		update := bson.M{
			"$set": bson.M{
				"latest_version": n.LatestVersion, "minimum_supported_version": n.MinimumSupportedVersion,
				"enforce_minimum_version": n.EnforceMinimumVersion, "download_url": n.DownloadURL, "updated_at": n.UpdatedAt,
			},
			"$inc": bson.M{"revision": 1},
		}
		opts := options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)
		var persisted PlatformVersions
		if err := s.coll.FindOneAndUpdate(ctx, bson.M{"_id": "global"}, update, opts).Decode(&persisted); err != nil {
			return PlatformVersions{}, fmt.Errorf("%w to MongoDB: %w", ErrPersist, err)
		}
		n = persisted
	} else {
		s.mu.RLock()
		n.Revision = s.cached.Revision + 1
		s.mu.RUnlock()
	}
	s.mu.Lock()
	s.cached, s.fetched = n, time.Now()
	s.mu.Unlock()
	return n, nil
}

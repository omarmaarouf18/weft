package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

// maxRestoreKeysPerUser bounds the keys of one user. An app that is removed
// deletes its key without telling us, so old ones pile up; the newest stay.
const maxRestoreKeysPerUser = 10

// ErrRestoreKeyTaken: the credential ID is already stored for another user.
var ErrRestoreKeyTaken = errors.New("store: restore key belongs to another user")

func (s *MongoDB) ensureRestoreKeyIndexes(ctx context.Context) error {
	if _, err := s.restoreKeys.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "created_at", Value: -1}},
	}); err != nil {
		return fmt.Errorf("restore_keys user_id index: %w", err)
	}
	return nil
}

// AddRestoreKey stores the key and drops the user's oldest ones above the
// limit.
func (s *MongoDB) AddRestoreKey(ctx context.Context, key *models.RestoreKey) error {
	// The filter names the user, so an ID stored for another user is not
	// matched and the upsert fails on the duplicate _id.
	_, err := s.restoreKeys.ReplaceOne(ctx, bson.M{"_id": key.CredentialID, "user_id": key.UserID}, key, options.Replace().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return ErrRestoreKeyTaken
	}
	if err != nil {
		return fmt.Errorf("store: add restore key: %w", err)
	}

	cur, err := s.restoreKeys.Find(ctx, bson.M{"user_id": key.UserID}, options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(maxRestoreKeysPerUser).
		SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return fmt.Errorf("store: list old restore keys: %w", err)
	}
	var old []models.RestoreKey
	if err := cur.All(ctx, &old); err != nil {
		return fmt.Errorf("store: list old restore keys: %w", err)
	}
	if len(old) == 0 {
		return nil
	}
	ids := make([]string, 0, len(old))
	for _, k := range old {
		ids = append(ids, k.CredentialID)
	}
	if _, err := s.restoreKeys.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}}); err != nil {
		return fmt.Errorf("store: delete old restore keys: %w", err)
	}
	return nil
}

// GetRestoreKey returns the key, or nil when there is none.
func (s *MongoDB) GetRestoreKey(ctx context.Context, credentialID string) (*models.RestoreKey, error) {
	var key models.RestoreKey
	err := s.restoreKeys.FindOne(ctx, bson.M{"_id": credentialID}).Decode(&key)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get restore key: %w", err)
	}
	return &key, nil
}

// TouchRestoreKey records a use of the key and reports whether it still
// exists.
func (s *MongoDB) TouchRestoreKey(ctx context.Context, credentialID string, now time.Time) (bool, error) {
	res, err := s.restoreKeys.UpdateOne(ctx, bson.M{"_id": credentialID}, bson.M{"$set": bson.M{"last_used_at": now}})
	if err != nil {
		return false, fmt.Errorf("store: touch restore key: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// DeleteRestoreKey removes one key of the user. A key that is not there is
// not an error.
func (s *MongoDB) DeleteRestoreKey(ctx context.Context, userID, credentialID string) error {
	if _, err := s.restoreKeys.DeleteOne(ctx, bson.M{"_id": credentialID, "user_id": userID}); err != nil {
		return fmt.Errorf("store: delete restore key: %w", err)
	}
	return nil
}

// DeleteRestoreKeys removes every key of the user.
func (s *MongoDB) DeleteRestoreKeys(ctx context.Context, userID string) error {
	if _, err := s.restoreKeys.DeleteMany(ctx, bson.M{"user_id": userID}); err != nil {
		return fmt.Errorf("store: delete restore keys: %w", err)
	}
	return nil
}

package store

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// EraseAccountData implements Store.
func (s *MongoDB) EraseAccountData(ctx context.Context, userIDs, contacts []string) error {
	in := bson.M{"$in": userIDs}
	if contacts == nil {
		contacts = []string{} // $in rejects null
	}

	// Every recipient is being deleted. This runs before the $pull below: a
	// notification left with no recipients at all would turn into a
	// broadcast to its whole tenant (UserNotificationFilter).
	if _, err := s.notifications.DeleteMany(ctx, bson.M{"$or": []bson.M{
		{"user_id": in},
		{"user_ids": bson.M{"$in": userIDs, "$not": bson.M{"$elemMatch": bson.M{"$nin": userIDs}}}},
	}}); err != nil {
		return fmt.Errorf("erase account notifications: %w", err)
	}

	for _, field := range []string{"user_ids", "read_by", "dismissed_by"} {
		if _, err := s.notifications.UpdateMany(ctx,
			bson.M{field: in},
			bson.M{"$pull": bson.M{field: in}},
		); err != nil {
			return fmt.Errorf("erase account from %s: %w", field, err)
		}
	}

	if _, err := s.adminSends.UpdateMany(ctx,
		bson.M{"$or": []bson.M{
			{"audience.user_id": in},
			{"audience.email": bson.M{"$in": contacts}},
			{"audience.phone": bson.M{"$in": contacts}},
		}},
		bson.M{"$unset": bson.M{"audience.email": "", "audience.phone": ""}},
	); err != nil {
		return fmt.Errorf("erase account from admin sends: %w", err)
	}
	return nil
}

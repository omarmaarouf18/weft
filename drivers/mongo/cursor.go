package mongo

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/bson"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// All reads every remaining document of cur into a slice and closes cur. The
// slice is empty, not nil, when there are none, so it encodes as [] in JSON.
//
//	cur, err := coll.Find(ctx, filter, options.Find().SetLimit(50))
//	if err != nil {
//		return nil, err
//	}
//	return mongo.All[Order](ctx, cur)
//
// It decodes like cur.All but reuses its decoding buffers, where the MongoDB
// driver allocates new ones (over 4 KiB) for each document. The documents are
// decoded with the default BSON registry: use cur.All if the client was given
// a registry or BSON options of its own (Connect gives it neither). As with
// cur.All, the whole result is held in memory: bound the query.
func All[T any](ctx context.Context, cur *gomongo.Cursor) ([]T, error) {
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	out := make([]T, 0, cur.RemainingBatchLength())
	for cur.Next(ctx) {
		var v T
		if err := bson.Unmarshal(cur.Current, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

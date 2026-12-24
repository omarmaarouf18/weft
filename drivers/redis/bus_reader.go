package redis

import (
	"context"

	goredis "github.com/redis/go-redis/v9"
)

// The wait of a subscription for messages (XREADGROUP BLOCK) occupies its
// connection nearly all the time. Taken from the shared pool, as many
// subscriptions as the pool has connections (10 per CPU) would make every
// other Redis call of the service (rate limits, kv, publishing) wait for one
// of those reads to end. So the reads have connections of their own.

// maxReaders caps the connections of a client used for blocking reads only:
// more than a service has subscriptions. They are opened as needed.
const maxReaders = 1000

// sentinelAddr is the Addr go-redis gives a client made by NewFailoverClient.
const sentinelAddr = "FailoverClient"

// reader returns the client a subscription waits for messages on, and what to
// call when it no longer does.
func (b *Bus) reader() (rdb *goredis.Client, done func()) {
	if b.readers != nil {
		return b.readers, func() {}
	}
	if b.rdb.Options().Addr == sentinelAddr {
		// A copy would not learn that Sentinel elected another master, and
		// would go on reading from the old one. The driver sets readers; for
		// any other caller the shared pool is the correct one.
		return b.rdb, func() {}
	}
	o := *b.rdb.Options()
	o.PoolSize, o.MaxActiveConns, o.MaxConcurrentDials = 1, 0, 0
	o.MinIdleConns, o.PipelineMinIdleConns = 0, 0
	o.PipelinePoolSize = -1 // no pipelines here
	// Client-side caching keeps a copy of read keys: there is nothing to cache.
	o.ClientSideCache, o.ClientSideCacheConfig = nil, nil
	o.PushNotificationProcessor = nil // rdb's own; every client registers handlers on its one
	c := goredis.NewClient(&o)
	return c, func() { _ = c.Close() }
}

// openReaders gives b a second client to the Sentinel master of o for its
// blocking reads. The caller closes the client after b.
func (b *Bus) openReaders(ctx context.Context, o ConnectOptions) (*goredis.Client, error) {
	c, err := connect(ctx, o, maxReaders)
	if err != nil {
		return nil, err
	}
	b.readers = c
	return c, nil
}

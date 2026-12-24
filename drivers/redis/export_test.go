package redis

import (
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// BacklogEvery shortens how often the driver reads the bus backlog, so a
// test sees the gauges without waiting backlogEvery.
func BacklogEvery(every time.Duration) Option { return func(d *Driver) { d.every = every } }

// SweepConsumers makes b treat consumers as stale after stale and look for
// them every interval. Call it before Subscribe.
func SweepConsumers(b *Bus, stale, every time.Duration) { b.staleAfter, b.sweepEvery = stale, every }

// LagFor is the lag Backlog reports for a group whose XINFO lag is lag, on
// a server whose INFO server reply is info.
func LagFor(info string, lag int64) int64 {
	if predatesLag(info) {
		return -1
	}
	return lag
}

// ReadsThrough reports whether b waits for messages on rdb itself.
func ReadsThrough(b *Bus, rdb *goredis.Client) bool {
	c, done := b.reader()
	defer done()
	return c == rdb
}

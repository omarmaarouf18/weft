package redis

import (
	"context"
	"errors"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
	goredis "github.com/redis/go-redis/v9"
)

// Limits is a ratelimit.Store on Redis: one Lua script per event keeps the
// check, the count and the lockout atomic across every instance.
type Limits struct{ rdb *goredis.Client }

// NewLimits returns a ratelimit.Store over rdb. Keys are
// "ratelimit:count:<key>" and "ratelimit:lockout:<key>".
func NewLimits(rdb *goredis.Client) *Limits { return &Limits{rdb: rdb} }

// eventScript applies a ratelimit.Policy (see Policy.LockoutFor).
// KEYS: count, lockout. ARGV: gate, limit, window ms, lockout ms, max ms, keep,
// fixed window.
var eventScript = goredis.NewScript(`
if ARGV[1] == '1' then
  local pttl = redis.call('PTTL', KEYS[2])
  if pttl > 0 then return {1, pttl} end
end
local count = redis.call('INCR', KEYS[1])
if count == 1 or ARGV[7] ~= '1' then redis.call('PEXPIRE', KEYS[1], ARGV[3]) end
local limit = tonumber(ARGV[2])
if count > limit then
  local d = tonumber(ARGV[4])
  local max = tonumber(ARGV[5])
  if max < d then max = d end
  local n = count - limit - 1
  while n > 0 and d < max do
    d = d * 2
    n = n - 1
  end
  if d > max then d = max end
  if ARGV[6] ~= '1' then redis.call('DEL', KEYS[1]) end
  redis.call('SET', KEYS[2], '1', 'PX', d)
  return {1, d}
end
return {0, 0}
`)

func keys(key string) []string {
	return []string{"ratelimit:count:" + key, "ratelimit:lockout:" + key}
}

func (l *Limits) event(ctx context.Context, key string, p ratelimit.Policy, gate bool) (ratelimit.Result, error) {
	g, keep, fixed := "0", "0", "0"
	if gate {
		g = "1"
	}
	if p.KeepCount {
		keep = "1"
	}
	if p.FixedWindow {
		fixed = "1"
	}
	res, err := eventScript.Run(ctx, l.rdb, keys(key), g, p.Limit,
		p.Window.Milliseconds(), p.Lockout.Milliseconds(), p.MaxLockout.Milliseconds(), keep, fixed).Int64Slice()
	if err != nil {
		return ratelimit.Result{}, err
	}
	if len(res) != 2 {
		return ratelimit.Result{}, errors.New("ratelimit: unexpected script reply")
	}
	return ratelimit.Result{Locked: res[0] == 1, RetryAfter: time.Duration(res[1]) * time.Millisecond}, nil
}

// Allow implements ratelimit.Store.
func (l *Limits) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	return l.event(ctx, key, p, true)
}

// Record implements ratelimit.Store.
func (l *Limits) Record(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	return l.event(ctx, key, p, false)
}

// Locked implements ratelimit.Store.
func (l *Limits) Locked(ctx context.Context, key string) (time.Duration, error) {
	d, err := l.rdb.PTTL(ctx, keys(key)[1]).Result()
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, nil
	}
	return d, nil
}

// Reset implements ratelimit.Store.
func (l *Limits) Reset(ctx context.Context, key string) error {
	return l.rdb.Del(ctx, keys(key)...).Err()
}

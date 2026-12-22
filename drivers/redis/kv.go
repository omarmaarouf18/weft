package redis

import (
	"context"
	"errors"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
	goredis "github.com/redis/go-redis/v9"
)

// KV is a kv.Store on Redis strings (GET, SET with PX, DEL). It also
// implements kv.SetNXer.
type KV struct {
	rdb    *goredis.Client
	prefix string
}

// NewKV returns a kv.Store over rdb. prefix is prepended to every key
// (default none).
func NewKV(rdb *goredis.Client, prefix string) *KV { return &KV{rdb: rdb, prefix: prefix} }

// Get implements kv.Store.
func (s *KV) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if key == "" {
		return nil, false, kv.ErrEmptyKey
	}
	v, err := s.rdb.Get(ctx, s.prefix+key).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// GetMany implements kv.BatchGetter with one MGET. Redis Cluster needs every
// key in one slot for MGET; the driver supports a single node or Sentinel.
func (s *KV) GetMany(ctx context.Context, keys []string) ([]kv.Value, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	full := make([]string, len(keys))
	for i, k := range keys {
		if k == "" {
			return nil, kv.ErrEmptyKey
		}
		full[i] = s.prefix + k
	}
	vals, err := s.rdb.MGet(ctx, full...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]kv.Value, len(keys))
	for i, v := range vals {
		if str, ok := v.(string); ok {
			out[i] = kv.Value{Data: []byte(str), Found: true}
		}
	}
	return out, nil
}

// Set implements kv.Store.
func (s *KV) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if key == "" {
		return kv.ErrEmptyKey
	}
	if ttl < 0 {
		ttl = 0 // no expiry; SET without PX also clears an earlier lifetime
	}
	return s.rdb.Set(ctx, s.prefix+key, value, ttl).Err()
}

// Delete implements kv.Store.
func (s *KV) Delete(ctx context.Context, key string) error {
	if key == "" {
		return kv.ErrEmptyKey
	}
	return s.rdb.Del(ctx, s.prefix+key).Err()
}

// Take implements kv.Store (GETDEL, Redis 6.2+).
func (s *KV) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if key == "" {
		return nil, false, kv.ErrEmptyKey
	}
	v, err := s.rdb.GetDel(ctx, s.prefix+key).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// Replace implements kv.Store (SET ... KEEPTTL XX).
func (s *KV) Replace(ctx context.Context, key string, value []byte) (bool, error) {
	if key == "" {
		return false, kv.ErrEmptyKey
	}
	err := s.rdb.SetArgs(ctx, s.prefix+key, value, goredis.SetArgs{KeepTTL: true, Mode: "XX"}).Err()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	return err == nil, err
}

var _ kv.SetNXer = (*KV)(nil)

// SetNX implements kv.SetNXer (SET ... NX PX).
func (s *KV) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	if key == "" {
		return false, kv.ErrEmptyKey
	}
	if ttl < 0 {
		ttl = 0 // no expiry
	}
	err := s.rdb.SetArgs(ctx, s.prefix+key, value, goredis.SetArgs{Mode: "NX", TTL: ttl}).Err()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	return err == nil, err
}

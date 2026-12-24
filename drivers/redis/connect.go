package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// ConnectOptions is how to reach Redis: a URI, or Sentinel when
// SentinelAddrs is set. With Sentinel the URI is still read for what the
// addresses do not say: user name, password, database and TLS (rediss://).
type ConnectOptions struct {
	URI              string   // redis[s]://[user:password@]host:port/db (or host:port)
	SentinelAddrs    []string // Sentinel failover when non-empty
	SentinelMaster   string   // default "mymaster"
	Password         string   // overrides the URI password with Sentinel
	SentinelPassword string
}

// Connect builds a client and pings it (5 s bound).
func Connect(ctx context.Context, o ConnectOptions) (*goredis.Client, error) {
	return connect(ctx, o, 0)
}

// connect is Connect with the pool size of a Sentinel client (0 is the
// go-redis default; without Sentinel, the URI sets it).
func connect(ctx context.Context, o ConnectOptions, sentinelPool int) (*goredis.Client, error) {
	var rdb *goredis.Client
	master := ""
	if len(o.SentinelAddrs) > 0 {
		master = strings.TrimSpace(o.SentinelMaster)
		if master == "" {
			master = "mymaster"
		}
		// Everything the URI says applies to the master, and TLS to the
		// Sentinels too: dropping one of them silently would connect without
		// encryption, as another user or to another database.
		from := &goredis.Options{}
		if o.URI != "" {
			var err error
			if from, err = parseURI(o.URI); err != nil {
				return nil, err
			}
		}
		password := o.Password
		if password == "" {
			password = from.Password
		}
		rdb = goredis.NewFailoverClient(&goredis.FailoverOptions{
			MasterName:              master,
			SentinelAddrs:           o.SentinelAddrs,
			Username:                from.Username,
			Password:                password,
			DB:                      from.DB,
			TLSConfig:               sentinelTLS(from.TLSConfig),
			SentinelPassword:        o.SentinelPassword,
			PoolSize:                sentinelPool,
			ReadBufferSize:          connBufferSize,
			WriteBufferSize:         connBufferSize,
			PipelineReadBufferSize:  pipelineBufferSize,
			PipelineWriteBufferSize: pipelineBufferSize,
		})
	} else {
		if o.URI == "" {
			return nil, fmt.Errorf("redis: no URI configured")
		}
		opts, err := parseURI(o.URI)
		if err != nil {
			return nil, err
		}
		sizeBuffers(opts)
		rdb = goredis.NewClient(opts)
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.Ping(pctx).Err(); err != nil {
		_ = rdb.Close()
		if master != "" {
			return nil, fmt.Errorf("redis: connect to Sentinel master %s: %w", master, err)
		}
		return nil, fmt.Errorf("redis: ping: %w", err)
	}
	return rdb, nil
}

// errURI names what is wrong without quoting the value: a URI holds the
// password, and go-redis's own errors repeat parts of it.
var errURI = errors.New("redis: REDIS_URI is not valid: want redis://[user:password@]host:port/db (rediss:// for TLS) or host:port")

// parseURI reads a Redis URI, or a bare host:port. Anything else is an
// error: used as an address, a mistyped URI would end up in the dial error
// with its password, and a mistyped rediss:// would connect without TLS.
func parseURI(uri string) (*goredis.Options, error) {
	uri = strings.TrimSpace(uri)
	if opts, err := goredis.ParseURL(uri); err == nil {
		return opts, nil
	}
	if strings.ContainsAny(uri, "/@?#% ") {
		return nil, errURI
	}
	_, port, err := net.SplitHostPort(uri)
	if err != nil {
		return nil, errURI
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return nil, errURI
	}
	return &goredis.Options{Addr: uri}, nil
}

// sentinelTLS is the URI's TLS policy without its server name: that is the
// URI's host, while Sentinel hands out the addresses really dialled, and Go
// then verifies each certificate against the address it dials.
func sentinelTLS(c *tls.Config) *tls.Config {
	if c == nil {
		return nil
	}
	c = c.Clone()
	c.ServerName = ""
	return c
}

// encrypted reports whether nobody on the network can read what o sends: TLS,
// or a Unix socket, which never leaves the machine.
func (o ConnectOptions) encrypted() bool {
	opts, err := parseURI(o.URI)
	if err != nil {
		return false
	}
	return opts.TLSConfig != nil || (opts.Network == "unix" && len(o.SentinelAddrs) == 0)
}

// Per-connection buffer sizes. go-redis defaults to 32 KiB read + 32 KiB
// write per pooled connection and 128 KiB + 128 KiB per pipeline connection,
// sized for large values and big pipelines. The kit sends small commands
// (rate-limit counters, kv entries, bus messages and acks), and a reply larger
// than the buffer is still read in full, only with more read calls. With up
// to 10 x GOMAXPROCS pooled connections, the defaults cost up to 64 KiB per
// concurrent Redis call; these cost 8 KiB.
const (
	connBufferSize     = 4 << 10
	pipelineBufferSize = 16 << 10
)

// sizeBuffers applies the kit's buffer sizes where the URI left the defaults.
func sizeBuffers(o *goredis.Options) {
	if o.ReadBufferSize == 0 {
		o.ReadBufferSize = connBufferSize
	}
	if o.WriteBufferSize == 0 {
		o.WriteBufferSize = connBufferSize
	}
	if o.PipelineReadBufferSize == 0 {
		o.PipelineReadBufferSize = pipelineBufferSize
	}
	if o.PipelineWriteBufferSize == 0 {
		o.PipelineWriteBufferSize = pipelineBufferSize
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

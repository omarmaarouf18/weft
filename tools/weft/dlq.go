package main

// weft dlq: read and replay the dead letters of the Redis bus
// (drivers/redis), which keeps a topic's messages in the stream
// <prefix><topic> and its dead letters in <prefix><topic>:dlq.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const dlqUsage = `usage: weft dlq list <topic> [--group g] [--limit n]
       weft dlq replay <topic> (--id <id>[,<id>...] ... | --all) [--group g] [--maxlen n]
common flags: [--prefix bus:]; Redis from REDIS_URI, or Sentinel with REDIS_SENTINEL_ADDRS,
REDIS_SENTINEL_MASTER_NAME, REDIS_PASSWORD and REDIS_SENTINEL_PASSWORD (as the services)`

// Dead-letter fields the bus adds to the original message fields: the
// original entry id, the group, the reason and the attempt.
var dlqOnlyFields = map[string]bool{"id": true, "g": true, "r": true, "a": true}

// dlqOptions are the flags of weft dlq.
type dlqOptions struct {
	prefix string
	group  string
	limit  int64
	ids    []string
	all    bool
	maxLen int64
}

// parseDLQFlags reads the flags after weft dlq <command> <topic>, in the
// forms --flag value and --flag=value.
func parseDLQFlags(cmd string, args []string) (dlqOptions, error) {
	o := dlqOptions{prefix: "bus:", limit: 100, maxLen: 100000}
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name == "--all" && !inline && cmd == "replay" {
			o.all = true
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				return o, fmt.Errorf("%s needs a value\n%s", name, dlqUsage)
			}
			i++
			value = args[i]
		}
		var err error
		switch {
		case name == "--prefix":
			o.prefix = value
		case name == "--group":
			err = validName("group", value)
			o.group = value
		case name == "--limit" && cmd == "list":
			o.limit, err = strconv.ParseInt(value, 10, 64)
			if err == nil && o.limit <= 0 {
				err = errors.New("--limit must be positive")
			}
		case name == "--maxlen" && cmd == "replay":
			o.maxLen, err = strconv.ParseInt(value, 10, 64)
			if err == nil && o.maxLen <= 0 {
				err = errors.New("--maxlen must be positive")
			}
		case name == "--id" && cmd == "replay":
			for _, id := range strings.Split(value, ",") {
				if id = strings.TrimSpace(id); id != "" {
					o.ids = append(o.ids, id)
				}
			}
		default:
			return o, fmt.Errorf("unknown flag %s for weft dlq %s\n%s", name, cmd, dlqUsage)
		}
		if err != nil {
			return o, fmt.Errorf("%s: %w", name, err)
		}
	}
	if cmd == "replay" && o.all == (len(o.ids) > 0) {
		return o, fmt.Errorf("weft dlq replay needs --id or --all (not both)\n%s", dlqUsage)
	}
	return o, nil
}

// validName applies the bus rule for topic and group names: letters,
// digits and . - _ : only.
func validName(kind, s string) error {
	if s == "" {
		return fmt.Errorf("%s is required", kind)
	}
	for _, c := range s {
		if !(c == '.' || c == '-' || c == '_' || c == ':' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return fmt.Errorf("%s %q may contain only letters, digits and . - _ :", kind, s)
		}
	}
	return nil
}

// runDLQ runs weft dlq list|replay; getenv supplies the Redis settings.
func runDLQ(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) < 2 || (args[0] != "list" && args[0] != "replay") {
		return errors.New(dlqUsage)
	}
	cmd, topic := args[0], args[1]
	if err := validName("topic", topic); err != nil {
		return err
	}
	o, err := parseDLQFlags(cmd, args[2:])
	if err != nil {
		return err
	}
	rdb, err := dlqClient(ctx, getenv)
	if err != nil {
		return err
	}
	defer rdb.Close()
	if cmd == "list" {
		return listDeadLetters(ctx, rdb, topic, o, out)
	}
	return replayDeadLetters(ctx, rdb, topic, o, out)
}

// dlqClient connects to Redis the way drivers/redis does, from the same
// environment variables, and pings it.
func dlqClient(ctx context.Context, getenv func(string) string) (goredis.UniversalClient, error) {
	uri := strings.TrimSpace(getenv("REDIS_URI"))
	var rdb goredis.UniversalClient
	if sentinels := splitComma(getenv("REDIS_SENTINEL_ADDRS")); len(sentinels) > 0 {
		master := strings.TrimSpace(getenv("REDIS_SENTINEL_MASTER_NAME"))
		if master == "" {
			master = "mymaster"
		}
		from := &goredis.Options{}
		if uri != "" {
			var err error
			if from, err = parseRedisURI(uri); err != nil {
				return nil, err
			}
		}
		password := getenv("REDIS_PASSWORD")
		if password == "" {
			password = from.Password
		}
		if from.TLSConfig != nil {
			from.TLSConfig.ServerName = "" // verify each address Sentinel names, not the URI's host
		}
		rdb = goredis.NewFailoverClient(&goredis.FailoverOptions{MasterName: master, SentinelAddrs: sentinels,
			Username: from.Username, Password: password, DB: from.DB, TLSConfig: from.TLSConfig,
			SentinelPassword: getenv("REDIS_SENTINEL_PASSWORD")})
	} else {
		if uri == "" {
			return nil, errors.New("set REDIS_URI (or REDIS_SENTINEL_ADDRS) to the Redis the services use")
		}
		opts, err := parseRedisURI(uri)
		if err != nil {
			return nil, err
		}
		rdb = goredis.NewClient(opts)
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.Ping(pctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis: ping: %w", err)
	}
	return rdb, nil
}

// parseRedisURI follows drivers/redis: a Redis URI or a bare host:port. The
// error never quotes the value, which holds the password.
func parseRedisURI(uri string) (*goredis.Options, error) {
	if opts, err := goredis.ParseURL(uri); err == nil {
		return opts, nil
	}
	_, port, err := net.SplitHostPort(uri)
	if err == nil {
		_, err = strconv.ParseUint(port, 10, 16)
	}
	if err != nil || strings.ContainsAny(uri, "/@?#% ") {
		return nil, errors.New("REDIS_URI is not valid: want redis://[user:password@]host:port/db (rediss:// for TLS) or host:port")
	}
	return &goredis.Options{Addr: uri}, nil
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// listDeadLetters prints the oldest dead letters of topic, one per line:
// dead-letter id, original id, group, attempt, reason and the payload
// (quoted, cut at 200 bytes).
func listDeadLetters(ctx context.Context, rdb goredis.UniversalClient, topic string, o dlqOptions, out io.Writer) error {
	dlq := o.prefix + topic + ":dlq"
	n, err := rdb.XLen(ctx, dlq).Result()
	if err != nil {
		return fmt.Errorf("read %s: %w", dlq, err)
	}
	if _, err := fmt.Fprintf(out, "%s: %d dead letter(s)\n", dlq, n); err != nil {
		return err
	}
	shown := int64(0)
	start := "-"
	for shown < o.limit {
		entries, err := rdb.XRangeN(ctx, dlq, start, "+", 100).Result()
		if err != nil {
			return fmt.Errorf("read %s: %w", dlq, err)
		}
		if len(entries) == 0 {
			break
		}
		for _, e := range entries {
			if o.group != "" && fieldString(e.Values["g"]) != o.group {
				continue
			}
			data := fieldString(e.Values["d"])
			if len(data) > 200 {
				data = data[:200] + "..."
			}
			if _, err := fmt.Fprintf(out, "%s\tid=%s\tgroup=%s\tattempt=%s\treason=%q\tdata=%q\n", e.ID,
				fieldString(e.Values["id"]), fieldString(e.Values["g"]), fieldString(e.Values["a"]),
				fieldString(e.Values["r"]), data); err != nil {
				return err
			}
			if shown++; shown == o.limit {
				break
			}
		}
		start = "(" + entries[len(entries)-1].ID
	}
	return nil
}

// replayDeadLetters publishes the selected dead letters to the topic
// again, as new entries with their original fields (payload, key, headers,
// publish time), and removes each from the dead-letter stream in the same
// transaction. A replayed message reaches every group of the topic.
func replayDeadLetters(ctx context.Context, rdb goredis.UniversalClient, topic string, o dlqOptions, out io.Writer) error {
	stream, dlq := o.prefix+topic, o.prefix+topic+":dlq"
	var entries []goredis.XMessage
	if o.all {
		start := "-"
		for {
			page, err := rdb.XRangeN(ctx, dlq, start, "+", 100).Result()
			if err != nil {
				return fmt.Errorf("read %s: %w", dlq, err)
			}
			if len(page) == 0 {
				break
			}
			entries = append(entries, page...)
			start = "(" + page[len(page)-1].ID
		}
	} else {
		for _, id := range o.ids {
			e, err := rdb.XRange(ctx, dlq, id, id).Result()
			if err != nil {
				return fmt.Errorf("read %s %s: %w", dlq, id, err)
			}
			if len(e) == 0 {
				return fmt.Errorf("%s has no dead letter %s (nothing was replayed; run weft dlq list %s)", dlq, id, topic)
			}
			entries = append(entries, e[0])
		}
	}
	replayed := 0
	for _, e := range entries {
		if o.group != "" && fieldString(e.Values["g"]) != o.group {
			continue
		}
		vals := map[string]any{}
		for k, v := range e.Values {
			if !dlqOnlyFields[k] {
				vals[k] = v
			}
		}
		if len(vals) == 0 {
			return fmt.Errorf("dead letter %s has no message fields; stopped after %d replayed", e.ID, replayed)
		}
		pipe := rdb.TxPipeline()
		add := pipe.XAdd(ctx, &goredis.XAddArgs{Stream: stream, MaxLen: o.maxLen, Approx: true, Values: vals})
		pipe.XDel(ctx, dlq, e.ID)
		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("replay %s: %w (stopped after %d replayed)", e.ID, err, replayed)
		}
		replayed++
		if _, err := fmt.Fprintf(out, "replayed %s as %s %s\n", e.ID, stream, add.Val()); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "%d dead letter(s) replayed to %s\n", replayed, stream)
	return err
}

func fieldString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

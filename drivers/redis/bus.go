package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/obs"
	goredis "github.com/redis/go-redis/v9"
)

// BusOptions tunes the Redis Streams bus.
type BusOptions struct {
	// Prefix for stream keys (default "bus:"), so topic "orders.created" is
	// stored at "bus:orders.created" and its dead letters at
	// "bus:orders.created:dlq".
	Prefix string
	// MaxLen caps each stream, and each dead-letter stream, at about this
	// many entries (default 100000). Trimming is approximate (XADD MAXLEN ~):
	// Redis drops whole internal nodes, so a stream can hold somewhat more,
	// never fewer. Trimming removes the oldest entries whether or not every
	// group has read them: a group that falls more than MaxLen entries
	// behind loses messages, which bus_consumer_lag shows before it happens.
	MaxLen int64
	Logger *slog.Logger
}

// Bus is a bus.Bus on Redis Streams consumer groups: durable, shared by
// every instance, with redelivery of failed and abandoned messages and a
// dead-letter stream per topic.
type Bus struct {
	rdb      *goredis.Client
	readers  *goredis.Client // for blocking reads, or nil (see reader)
	prefix   string
	maxLen   int64
	log      *slog.Logger
	consumer string

	mu     sync.Mutex
	closed bool
	cancel []context.CancelFunc
	subs   map[subKey]bool
	// noLag is set once the server is known to predate Redis 7, which
	// reports no lag (go-redis then reads it as 0).
	noLag, versionKnown bool
	wg                  sync.WaitGroup
}

type subKey struct{ topic, group string }

// NewBus builds a bus over rdb.
func NewBus(rdb *goredis.Client, o BusOptions) *Bus {
	if o.Prefix == "" {
		o.Prefix = "bus:"
	}
	if o.MaxLen <= 0 {
		o.MaxLen = 100000
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Bus{rdb: rdb, prefix: o.Prefix, maxLen: o.MaxLen, log: o.Logger, consumer: consumerName()}
}

func consumerName() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "instance"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b[:]))
}

func (b *Bus) stream(topic string) string { return b.prefix + topic }
func (b *Bus) dlq(topic string) string    { return b.prefix + topic + ":dlq" }

// Publish implements bus.Bus.
func (b *Bus) Publish(ctx context.Context, topic string, data []byte, opts ...bus.PublishOption) (string, error) {
	if err := bus.ValidateName("topic", topic); err != nil {
		return "", err
	}
	po := bus.PublishSettings(opts...)
	hdr, err := json.Marshal(bus.InjectTrace(ctx, po.Headers))
	if err != nil {
		return "", fmt.Errorf("bus: headers: %w", err)
	}
	id, err := b.rdb.XAdd(ctx, &goredis.XAddArgs{
		Stream: b.stream(topic),
		MaxLen: b.maxLen,
		Approx: true,
		Values: map[string]any{"d": data, "k": po.Key, "h": string(hdr), "t": strconv.FormatInt(time.Now().UnixMilli(), 10)},
	}).Result()
	if err != nil {
		return "", fmt.Errorf("bus: publish %s: %w", topic, err)
	}
	return id, nil
}

// Subscribe implements bus.Bus.
func (b *Bus) Subscribe(ctx context.Context, topic, group string, h bus.Handler, opts ...bus.SubscribeOption) error {
	if err := bus.ValidateName("topic", topic); err != nil {
		return err
	}
	if err := bus.ValidateName("group", group); err != nil {
		return err
	}
	so := bus.SubscribeSettings(opts...)
	start := "$"
	if so.FromStart {
		start = "0"
	}
	if err := b.rdb.XGroupCreateMkStream(ctx, b.stream(topic), group, start).Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("bus: create group %s/%s: %w", topic, group, err)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("bus: closed")
	}
	cctx, cancel := context.WithCancel(ctx)
	b.cancel = append(b.cancel, cancel)
	if b.subs == nil {
		b.subs = map[subKey]bool{}
	}
	b.subs[subKey{topic, group}] = true
	b.mu.Unlock()

	sub := &redisSub{b: b, topic: topic, group: group, h: h, o: so, sem: make(chan struct{}, so.Concurrency)}
	b.wg.Add(2)
	go func() { defer b.wg.Done(); sub.readLoop(cctx) }()
	go func() { defer b.wg.Done(); sub.claimLoop(cctx) }()
	return nil
}

// Close implements bus.Bus.
func (b *Bus) Close() error {
	b.mu.Lock()
	b.closed = true
	for _, c := range b.cancel {
		c()
	}
	b.cancel = nil
	b.mu.Unlock()
	b.wg.Wait()
	return nil
}

// DeadLetters implements bus.Bus.
func (b *Bus) DeadLetters(ctx context.Context, topic string, n int) ([]bus.DeadLetter, error) {
	if n <= 0 {
		n = 100
	}
	entries, err := b.rdb.XRangeN(ctx, b.dlq(topic), "-", "+", int64(n)).Result()
	if err != nil {
		return nil, fmt.Errorf("bus: read dead letters %s: %w", topic, err)
	}
	out := make([]bus.DeadLetter, 0, len(entries))
	for _, e := range entries {
		m := decode(topic, e)
		m.ID = str(e.Values["id"])
		if a, err := strconv.Atoi(str(e.Values["a"])); err == nil {
			m.Attempt = a
		}
		out = append(out, bus.DeadLetter{Message: m, Group: str(e.Values["g"]), Reason: str(e.Values["r"])})
	}
	return out, nil
}

// Backlog is where one consumer group stands on one topic.
type Backlog struct {
	Topic string // the topic, without the stream prefix
	Group string // the consumer group
	// Pending counts messages delivered to the group and not yet
	// acknowledged: in a handler, waiting for redelivery, or abandoned by a
	// stopped instance until another one claims them.
	Pending int64
	// Lag counts messages in the stream not yet delivered to the group, or
	// -1 when Redis cannot tell (before Redis 7, or after entries the group
	// had not read were trimmed or deleted).
	Lag int64
	// Length is the number of entries in the topic's stream (bounded by
	// MaxLen), and DeadLetters the number in its dead-letter stream.
	Length      int64
	DeadLetters int64
}

// Backlog reports every topic and group this bus subscribed to, sorted by
// topic, then group. A group that does not exist (yet) is left out.
func (b *Bus) Backlog(ctx context.Context) ([]Backlog, error) {
	b.mu.Lock()
	keys := make([]subKey, 0, len(b.subs))
	for k := range b.subs {
		keys = append(keys, k)
	}
	b.mu.Unlock()
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].topic != keys[j].topic {
			return keys[i].topic < keys[j].topic
		}
		return keys[i].group < keys[j].group
	})
	out := make([]Backlog, 0, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	noLag := b.serverHasNoLag(ctx)
	groups := map[string][]goredis.XInfoGroup{}
	for _, k := range keys {
		g, seen := groups[k.topic]
		if !seen {
			var err error
			g, err = b.rdb.XInfoGroups(ctx, b.stream(k.topic)).Result()
			if err != nil && !isNoKey(err) {
				return nil, fmt.Errorf("bus: backlog %s: %w", k.topic, err)
			}
			groups[k.topic] = g
		}
		for _, gi := range g {
			if gi.Name != k.group {
				continue
			}
			length, err := b.rdb.XLen(ctx, b.stream(k.topic)).Result()
			if err != nil {
				return nil, fmt.Errorf("bus: backlog %s: %w", k.topic, err)
			}
			dead, err := b.rdb.XLen(ctx, b.dlq(k.topic)).Result()
			if err != nil {
				return nil, fmt.Errorf("bus: backlog %s: %w", k.topic, err)
			}
			lag := gi.Lag
			if noLag {
				lag = -1
			}

			out = append(out, Backlog{Topic: k.topic, Group: k.group, Pending: gi.Pending, Lag: lag, Length: length, DeadLetters: dead})
		}
	}
	return out, nil
}

// serverHasNoLag reports whether the server predates Redis 7 and so has no
// consumer-group lag. It asks once and remembers the answer. A server that
// refuses INFO, or does not name its version, is taken at its word: the
// lag it reports is used.
func (b *Bus) serverHasNoLag(ctx context.Context) bool {
	b.mu.Lock()
	known, noLag := b.versionKnown, b.noLag
	b.mu.Unlock()
	if known {
		return noLag
	}
	info, err := b.rdb.Info(ctx, "server").Result()
	if err != nil && ctx.Err() != nil {
		return false // ask again next time
	}
	noLag = err == nil && predatesLag(info)
	b.mu.Lock()
	b.versionKnown, b.noLag = true, noLag
	b.mu.Unlock()
	return noLag
}

// predatesLag reports whether INFO server names a version before Redis 7.
func predatesLag(info string) bool {
	v := majorVersion(info)
	return v > 0 && v < 7
}

// majorVersion reads redis_version from INFO server, or 0 if absent.
func majorVersion(info string) int {
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "redis_version:"); ok {
			major, _, _ := strings.Cut(v, ".")
			n, _ := strconv.Atoi(major)
			return n
		}
	}
	return 0
}

func isNoKey(err error) bool { return err != nil && strings.Contains(err.Error(), "no such key") }

// watchBacklog sets the backlog gauges every interval until ctx ends. A
// failed read is logged and leaves the gauges at their last values.
func (b *Bus) watchBacklog(ctx context.Context, r *obs.Registry, service string, every time.Duration) {
	pending := r.NewGauge("bus_consumer_pending", "Messages delivered to a consumer group and not yet acknowledged.", "service", "topic", "group")
	lag := r.NewGauge("bus_consumer_lag", "Messages in the stream not yet delivered to a consumer group, or -1 when Redis cannot tell (entries the group had not read were trimmed or deleted).", "service", "topic", "group")
	length := r.NewGauge("bus_stream_length", "Entries in a topic's stream, bounded by MaxLen.", "service", "topic")
	dead := r.NewGauge("bus_dead_letters", "Entries in a topic's dead-letter stream.", "service", "topic")
	for {
		bl, err := b.Backlog(ctx)
		if err != nil && ctx.Err() == nil {
			b.log.Warn("bus: reading the backlog failed", slog.String("error", err.Error()))
		}
		for _, x := range bl {
			pending.Set(float64(x.Pending), service, x.Topic, x.Group)
			lag.Set(float64(x.Lag), service, x.Topic, x.Group)
			length.Set(float64(x.Length), service, x.Topic)
			dead.Set(float64(x.DeadLetters), service, x.Topic)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

type redisSub struct {
	b     *Bus
	topic string
	group string
	h     bus.Handler
	o     bus.SubscribeConfig
	sem   chan struct{}
	wg    sync.WaitGroup
}

func (s *redisSub) readLoop(ctx context.Context) {
	defer s.wg.Wait()
	stream := s.b.stream(s.topic)
	rdb, done := s.b.reader()
	defer done()
	for ctx.Err() == nil {
		res, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
			Group:    s.group,
			Consumer: s.b.consumer,
			Streams:  []string{stream, ">"},
			Count:    int64(s.o.Concurrency),
			Block:    s.o.Block,
		}).Result()
		if err != nil {
			if errors.Is(err, goredis.Nil) || ctx.Err() != nil {
				continue
			}
			if strings.Contains(err.Error(), "NOGROUP") {
				// The stream was deleted (for example FLUSHALL); recreate.
				_ = s.b.rdb.XGroupCreateMkStream(ctx, stream, s.group, "$").Err()
				continue
			}
			s.b.log.Warn("bus: read failed", slog.String("topic", s.topic), slog.String("group", s.group), slog.String("error", err.Error()))
			sleep(ctx, time.Second)
			continue
		}
		for _, st := range res {
			for _, e := range st.Messages {
				s.dispatch(ctx, e, 1)
			}
		}
	}
}

// claimLoop takes over messages that stayed pending longer than claimIdle:
// failed attempts (left unacknowledged) and messages of crashed instances.
func (s *redisSub) claimLoop(ctx context.Context) {
	tick := s.o.ClaimIdle / 2
	if tick < 50*time.Millisecond {
		tick = 50 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	stream := s.b.stream(s.topic)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		start := "0-0"
		for ctx.Err() == nil {
			msgs, next, err := s.b.rdb.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
				Stream: stream, Group: s.group, Consumer: s.b.consumer,
				MinIdle: s.o.ClaimIdle, Start: start, Count: 50,
			}).Result()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, goredis.Nil) {
					s.b.log.Warn("bus: claim failed", slog.String("topic", s.topic), slog.String("error", err.Error()))
				}
				break
			}
			for _, e := range msgs {
				attempt := s.deliveries(ctx, e.ID)
				if attempt > s.o.MaxDeliveries {
					s.deadLetter(ctx, e, attempt-1, "max deliveries exceeded")
					continue
				}
				s.dispatch(ctx, e, attempt)
			}
			if next == "0-0" || next == "" || len(msgs) == 0 {
				break
			}
			start = next
		}
	}
}

// deliveries returns the delivery count Redis keeps for id (already
// incremented by the claim that handed it to us).
func (s *redisSub) deliveries(ctx context.Context, id string) int {
	p, err := s.b.rdb.XPendingExt(ctx, &goredis.XPendingExtArgs{
		Stream: s.b.stream(s.topic), Group: s.group, Start: id, End: id, Count: 1,
	}).Result()
	if err != nil || len(p) == 0 {
		return 1
	}
	return int(p[0].RetryCount)
}

func (s *redisSub) dispatch(ctx context.Context, e goredis.XMessage, attempt int) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	s.wg.Add(1)
	go func() {
		defer func() { <-s.sem; s.wg.Done() }()
		m := decode(s.topic, e)
		m.Attempt = attempt
		err := s.call(ctx, m)
		// Acks and dead-lettering must survive shutdown of the read loop.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		switch {
		case err == nil:
			if aerr := s.b.rdb.XAck(actx, s.b.stream(s.topic), s.group, e.ID).Err(); aerr != nil {
				s.b.log.Warn("bus: ack failed", slog.String("topic", s.topic), slog.String("id", e.ID), slog.String("error", aerr.Error()))
			}
		case bus.IsPermanent(err):
			s.deadLetter(actx, e, attempt, err.Error())
		case attempt >= s.o.MaxDeliveries:
			s.deadLetter(actx, e, attempt, err.Error())
		default:
			s.b.log.Warn("bus: handler failed, will retry", slog.String("topic", s.topic), slog.String("group", s.group),
				slog.String("id", e.ID), slog.Int("attempt", attempt), slog.String("error", err.Error()))
		}
	}()
}

func (s *redisSub) call(ctx context.Context, m bus.Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bus: handler panic: %v", r)
		}
	}()
	hctx, cancel := context.WithTimeout(bus.ExtractTrace(ctx, m.Headers), s.o.HandlerTimeout)
	defer cancel()
	return s.h(hctx, m)
}

func (s *redisSub) deadLetter(ctx context.Context, e goredis.XMessage, attempt int, reason string) {
	vals := map[string]any{"id": e.ID, "g": s.group, "r": reason, "a": strconv.Itoa(attempt)}
	for k, v := range e.Values {
		vals[k] = v
	}
	pipe := s.b.rdb.TxPipeline()
	pipe.XAdd(ctx, &goredis.XAddArgs{Stream: s.b.dlq(s.topic), MaxLen: s.b.maxLen, Approx: true, Values: vals})
	pipe.XAck(ctx, s.b.stream(s.topic), s.group, e.ID)
	if _, err := pipe.Exec(ctx); err != nil {
		s.b.log.Error("bus: dead-lettering failed", slog.String("topic", s.topic), slog.String("id", e.ID), slog.String("error", err.Error()))
		return
	}
	s.b.log.Error("bus: message dead-lettered", slog.String("topic", s.topic), slog.String("group", s.group),
		slog.String("id", e.ID), slog.Int("attempt", attempt), slog.String("reason", reason))
}

func decode(topic string, e goredis.XMessage) bus.Message {
	m := bus.Message{ID: e.ID, Topic: topic, Key: str(e.Values["k"]), Data: []byte(str(e.Values["d"]))}
	if h := str(e.Values["h"]); h != "" {
		_ = json.Unmarshal([]byte(h), &m.Headers)
	}
	if ms, err := strconv.ParseInt(str(e.Values["t"]), 10, 64); err == nil {
		m.PublishedAt = time.UnixMilli(ms)
	}
	return m
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

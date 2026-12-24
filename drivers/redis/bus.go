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
// dead-letter stream per topic. While a message waits for a handler or is in
// one, the bus renews its claim every third of ClaimIdle, so no instance takes
// it over; that stops when the process dies, or when a handler outlives its
// HandlerTimeout.
//
// Every instance is a consumer of the group under a name of its own. It
// removes that consumer when it stops, unless messages are still pending on
// it; running instances remove what crashed ones left, an hour later.
type Bus struct {
	rdb      *goredis.Client
	readers  *goredis.Client // for blocking reads, or nil (see reader)
	prefix   string
	maxLen   int64
	log      *slog.Logger
	consumer string
	// Consumers of the group with nothing pending and no sign of life for
	// staleAfter are removed, looked for at the start and every sweepEvery.
	staleAfter, sweepEvery time.Duration

	mu     sync.Mutex
	closed bool
	stop   []context.CancelFunc // end consumption
	abort  []context.CancelFunc // cancel running handlers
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
	return &Bus{rdb: rdb, prefix: o.Prefix, maxLen: o.MaxLen, log: o.Logger, consumer: consumerName(), staleAfter: time.Hour, sweepEvery: time.Hour}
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
	cctx, stop := context.WithCancel(ctx)
	hctx, abort := context.WithCancel(context.WithoutCancel(ctx))
	b.stop, b.abort = append(b.stop, stop), append(b.abort, abort)
	if b.subs == nil {
		b.subs = map[subKey]bool{}
	}
	b.subs[subKey{topic, group}] = true
	b.wg.Add(1)
	b.mu.Unlock()

	sub := &redisSub{b: b, topic: topic, group: group, h: h, o: so, hctx: hctx, sem: make(chan struct{}, so.Concurrency), held: map[*lease]struct{}{}}
	go func() { defer b.wg.Done(); sub.run(cctx) }()
	return nil
}

var _ bus.Drainer = (*Bus)(nil)

// abortGrace is how long Drain waits for handlers to return after it
// cancelled them, and for a blocked read to end.
const abortGrace = 3 * time.Second

// Close implements bus.Bus.
func (b *Bus) Close() error { return b.Drain(context.Background()) }

// Drain implements bus.Drainer.
func (b *Bus) Drain(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	for _, stop := range b.stop {
		stop()
	}
	abort := b.abort
	b.mu.Unlock()

	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = fmt.Errorf("bus: drain cut short: %w", ctx.Err())
	}
	for _, cancel := range abort {
		cancel()
	}
	if err != nil {
		select {
		case <-done:
		case <-time.After(abortGrace):
		}
	}
	return err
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
	hctx  context.Context // parent of every handler's context; outlives consumption
	sem   chan struct{}
	wg    sync.WaitGroup // running handlers

	mu   sync.Mutex
	held map[*lease]struct{}
}

// lease is this instance's claim to one message, from the moment it is
// fetched until its handler is done. It expires, so that handlers which
// ignore their context and hang do not keep messages from other instances.
type lease struct {
	id      string
	renewed time.Time // when Redis last reset the message's idle time
	expires time.Time // no renewal after this
}

// queueTimeouts bounds, in HandlerTimeouts, how long a fetched message may
// wait for a handler. readLoop and claimLoop each queue at most Concurrency
// messages, so the last one starts within two unless handlers hang.
const queueTimeouts = 3

// run consumes until ctx ends, then waits for the running handlers.
func (s *redisSub) run(ctx context.Context) {
	stopRenewing := make(chan struct{})
	var renewing, loops sync.WaitGroup
	renewing.Add(1)
	go func() { defer renewing.Done(); s.renewLoop(stopRenewing) }()
	loops.Add(2)
	go func() { defer loops.Done(); s.readLoop(ctx) }()
	go func() { defer loops.Done(); s.claimLoop(ctx) }()
	loops.Wait()
	s.wg.Wait()
	close(stopRenewing)
	renewing.Wait()
	s.removeConsumers(s.b.consumer)
}

// removeConsumersScript deletes the consumer named ARGV[2] and every consumer
// idle for longer than ARGV[3] ms from group ARGV[1], but never one with
// pending messages: XGROUP DELCONSUMER would drop those, and nobody would
// receive them again. It is a script so that no message can become pending
// between the check and the deletion. A live consumer that is deleted by
// mistake loses nothing: Redis creates it again on its next read.
var removeConsumersScript = goredis.NewScript(`
local removed = 0
for _, c in ipairs(redis.call('XINFO', 'CONSUMERS', KEYS[1], ARGV[1])) do
  local f = {}
  for i = 1, #c, 2 do f[c[i]] = c[i + 1] end
  if f['pending'] == 0 and (f['name'] == ARGV[2] or f['idle'] > tonumber(ARGV[3])) then
    redis.call('XGROUP', 'DELCONSUMER', KEYS[1], ARGV[1], f['name'])
    removed = removed + 1
  end
end
return removed
`)

// removeConsumers removes stale consumers of the group, and the one named
// self if that is not empty. Leftover consumers cost memory but do no harm,
// so a failure is only logged.
func (s *redisSub) removeConsumers(self string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.hctx), 2*time.Second)
	defer cancel()
	err := removeConsumersScript.Run(ctx, s.b.rdb, []string{s.b.stream(s.topic)}, s.group, self, s.b.staleAfter.Milliseconds()).Err()
	if err != nil && !isNoKey(err) && !strings.Contains(err.Error(), "NOGROUP") {
		s.b.log.Warn("bus: removing old consumers failed", slog.String("topic", s.topic), slog.String("group", s.group), slog.String("error", err.Error()))
	}
}

// hold records that this instance has the messages, so renewLoop keeps them.
func (s *redisSub) hold(msgs []goredis.XMessage) []*lease {
	now := time.Now()
	out := make([]*lease, len(msgs))
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range msgs {
		out[i] = &lease{id: e.ID, renewed: now, expires: now.Add(queueTimeouts * s.o.HandlerTimeout)}
		s.held[out[i]] = struct{}{}
	}
	return out
}

// start marks l as in a handler. It reports false when the claim was not
// renewed in time while the message was queued: another instance may be
// handling it by now, and if none is, it is redelivered.
func (s *redisSub) start(l *lease) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	l.expires = now.Add(s.o.HandlerTimeout)
	return now.Sub(l.renewed) < s.o.ClaimIdle
}

func (s *redisSub) release(l *lease) {
	s.mu.Lock()
	delete(s.held, l)
	s.mu.Unlock()
}

// renewHeld reports whether this instance already has message id queued or in
// a handler, and if so counts the claim that returned it as a renewal.
func (s *redisSub) renewHeld(id string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for l := range s.held {
		if l.id == id && now.Before(l.expires) {
			l.renewed = now
			return true
		}
	}
	return false
}

// renewLoop resets the idle time of the held messages in Redis, well before
// it reaches ClaimIdle, so that no claimLoop takes a message whose handler is
// still busy. It sends nothing while no message is held for that long.
func (s *redisSub) renewLoop(stop <-chan struct{}) {
	t := time.NewTicker(max(s.o.ClaimIdle/3, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.renew()
		}
	}
}

func (s *redisSub) renew() {
	now := time.Now()
	var due []*lease
	var ids []string
	s.mu.Lock()
	for l := range s.held {
		// Past ClaimIdle without a renewal (Redis was unreachable) another
		// instance may have the message: claiming it back would take it from
		// a running handler. If it is still ours, claimLoop finds it.
		if now.Before(l.expires) && now.Sub(l.renewed) < s.o.ClaimIdle {
			due = append(due, l)
			ids = append(ids, l.id)
		}
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.hctx), 5*time.Second)
	defer cancel()
	// JUSTID leaves the delivery count alone.
	err := s.b.rdb.XClaimJustID(ctx, &goredis.XClaimArgs{
		Stream: s.b.stream(s.topic), Group: s.group, Consumer: s.b.consumer, Messages: ids,
	}).Err()
	if err != nil {
		s.b.log.Warn("bus: renewing claims failed, messages may be handled twice", slog.String("topic", s.topic), slog.String("group", s.group),
			slog.Int("messages", len(ids)), slog.String("error", err.Error()))
		return
	}
	s.mu.Lock()
	for _, l := range due {
		l.renewed = now
	}
	s.mu.Unlock()
}

func (s *redisSub) readLoop(ctx context.Context) {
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
			for i, l := range s.hold(st.Messages) {
				s.dispatch(ctx, st.Messages[i], l, 1)
			}
		}
	}
}

// claimLoop takes over messages that stayed pending longer than claimIdle:
// failed attempts (left unacknowledged) and messages of crashed instances. It
// takes no more at a time than it has handlers for, so the rest stay free for
// the other instances.
func (s *redisSub) claimLoop(ctx context.Context) {
	tick := s.o.ClaimIdle / 2
	if tick < 50*time.Millisecond {
		tick = 50 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	stream := s.b.stream(s.topic)
	var swept time.Time
	for {
		if time.Since(swept) >= s.b.sweepEvery {
			s.removeConsumers("")
			swept = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		start := "0-0"
		for ctx.Err() == nil {
			msgs, next, err := s.b.rdb.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
				Stream: stream, Group: s.group, Consumer: s.b.consumer,
				MinIdle: s.o.ClaimIdle, Start: start, Count: int64(s.o.Concurrency),
			}).Result()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, goredis.Nil) {
					s.b.log.Warn("bus: claim failed", slog.String("topic", s.topic), slog.String("error", err.Error()))
				}
				break
			}
			// Hold the whole batch first: the later ones wait for a handler.
			fresh := msgs[:0]
			for _, e := range msgs {
				if !s.renewHeld(e.ID) {
					fresh = append(fresh, e)
				}
			}
			for i, l := range s.hold(fresh) {
				e := fresh[i]
				attempt := s.deliveries(ctx, e.ID)
				if attempt > s.o.MaxDeliveries {
					s.deadLetter(ctx, e, attempt-1, "max deliveries exceeded")
					s.release(l)
					continue
				}
				s.dispatch(ctx, e, l, attempt)
			}
			if next == "0-0" || next == "" {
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

// dispatch runs the handler on e once one is free. After ctx ends, or when the
// claim was lost while waiting, it starts nothing: the message stays pending
// and is claimed like an abandoned one.
func (s *redisSub) dispatch(ctx context.Context, e goredis.XMessage, l *lease, attempt int) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		s.release(l)
		return
	}
	if ctx.Err() != nil || !s.start(l) {
		<-s.sem
		s.release(l)
		return
	}
	s.wg.Add(1)
	go func() {
		defer func() { s.release(l); <-s.sem; s.wg.Done() }()
		m := decode(s.topic, e)
		m.Attempt = attempt
		err := s.call(m)
		// Acks and dead-lettering must survive a cancelled handler.
		actx, cancel := context.WithTimeout(context.WithoutCancel(s.hctx), 5*time.Second)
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

func (s *redisSub) call(m bus.Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bus: handler panic: %v", r)
		}
	}()
	hctx, cancel := context.WithTimeout(bus.ExtractTrace(s.hctx, m.Headers), s.o.HandlerTimeout)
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

// Package kafka provides a kafka-go event bus adapter for maniflex events.
//
// Events are published to Kafka topics derived from the event Type
// (e.g. "invoice.created"). The event Subject is used as the partition key
// for consistent ordering of records related to the same entity.
//
// Consumer groups provide at-least-once delivery. A subscription reads one
// topic per event type it lists. There is no topic that receives every event,
// so Subscribe refuses wildcard patterns and an empty Patterns; see
// Bus.Subscribe.
//
// # Connecting securely
//
// Connections are plaintext and unauthenticated by default. Set Config.TLS,
// Config.SASL, or both — every connection the Bus makes shares one dialer, so
// they apply to publishing, consuming and topic creation alike:
//
//	import "github.com/segmentio/kafka-go/sasl/scram"
//
//	m, err := scram.Mechanism(scram.SHA512, user, pass)
//	bus := kafka.New(brokers, "myapp", kafka.Config{
//	    TLS:  &tls.Config{},
//	    SASL: m,
//	})
package kafka

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl"

	"github.com/xaleel/maniflex/events"
)

// defaultDialTimeout bounds a connection attempt, so an unreachable or
// black-holed broker fails rather than hanging the caller indefinitely.
const defaultDialTimeout = 10 * time.Second

// Config holds optional Kafka configuration. Zero values fall back to the
// defaults below.
type Config struct {
	// NumPartitions is the number of partitions for newly created topics.
	// Default: 3. A value of 1 disables the per-Subject partition key benefit.
	NumPartitions int
	// ReplicationFactor is the replication factor for newly created topics.
	// Default: 1 (suitable for single-broker dev clusters).
	ReplicationFactor int

	// TLS enables encrypted connections to the brokers. Nil means plaintext,
	// which was previously the only option this adapter offered (audit EV-12) —
	// so a managed cluster, or any broker reached over a network you do not
	// control, could not be used at all without it.
	//
	// A zero &tls.Config{} is enough for a broker with a publicly trusted
	// certificate; set RootCAs for a private CA, and Certificates for mutual TLS.
	TLS *tls.Config

	// SASL authenticates to the brokers. Nil means no authentication.
	//
	// Build one with kafka-go's own mechanisms so every mechanism it supports is
	// available here without this package having to enumerate them:
	//
	//	import "github.com/segmentio/kafka-go/sasl/plain"
	//	Config{SASL: plain.Mechanism{Username: u, Password: p}}
	//
	//	import "github.com/segmentio/kafka-go/sasl/scram"
	//	m, err := scram.Mechanism(scram.SHA512, u, p)
	//	Config{SASL: m}
	//
	// SASL/PLAIN sends credentials in the clear: pair it with TLS, or the
	// password is on the wire.
	SASL sasl.Mechanism

	// DialTimeout bounds a single connection attempt. Default: 10s.
	DialTimeout time.Duration
}

// Bus is a kafka-go event bus.
type Bus struct {
	brokers       []string
	prefix        string
	cfg           Config
	dialer        *kafkago.Dialer
	writer        *kafkago.Writer
	ensuredTopics sync.Map // topic string → struct{}

	// newReader builds a subscription's consumer-group reader: kafka-go's,
	// except in tests, which have no broker.
	newReader func(kafkago.ReaderConfig) reader

	// held is the set of topic and consumer-group pairs read by running
	// subscriptions, so a second one in the same group is refused.
	mu   sync.Mutex
	held map[string]bool
}

// reader is the part of *kafkago.Reader a consumer uses.
type reader interface {
	FetchMessage(ctx context.Context) (kafkago.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafkago.Message) error
	Close() error
}

func newKafkaReader(cfg kafkago.ReaderConfig) reader { return kafkago.NewReader(cfg) }

// New creates a Kafka Bus. brokers is a list of bootstrap broker addresses
// ("localhost:9092"). prefix is prepended to topic names with a dot separator
// ("myapp" → topic "myapp.invoice.created").
//
// A single goroutine-safe Writer is held for the lifetime of the Bus; call
// Close when the Bus is no longer needed.
func New(brokers []string, prefix string, cfgs ...Config) *Bus {
	cfg := Config{NumPartitions: 3, ReplicationFactor: 1, DialTimeout: defaultDialTimeout}
	if len(cfgs) > 0 {
		in := cfgs[0]
		if in.NumPartitions > 0 {
			cfg.NumPartitions = in.NumPartitions
		}
		if in.ReplicationFactor > 0 {
			cfg.ReplicationFactor = in.ReplicationFactor
		}
		if in.DialTimeout > 0 {
			cfg.DialTimeout = in.DialTimeout
		}
		// No zero-value guard: nil is a meaningful value for both (plaintext,
		// unauthenticated), and there is nothing to fall back to.
		cfg.TLS = in.TLS
		cfg.SASL = in.SASL
	}

	// One dialer for every connection this Bus makes — the writer, each
	// consumer-group reader, and both admin dials in createTopic. They are
	// separate code paths and each opens its own socket, so TLS or SASL applied
	// to only some of them fails partway through rather than at connect: a
	// publish would succeed while topic creation was refused, or vice versa
	// (audit EV-12).
	dialer := &kafkago.Dialer{
		Timeout:       cfg.DialTimeout,
		DualStack:     true,
		TLS:           cfg.TLS,
		SASLMechanism: cfg.SASL,
	}

	w := kafkago.NewWriter(kafkago.WriterConfig{
		Brokers:  brokers,
		Balancer: &kafkago.Hash{},
		Dialer:   dialer,

		// Topic is intentionally empty: each Message.Topic is used instead,
		// allowing the single writer to route to any topic.
	})
	return &Bus{brokers: brokers, prefix: prefix, cfg: cfg, dialer: dialer, writer: w, newReader: newKafkaReader}
}

func (b *Bus) topic(eventType string) string {
	if b.prefix != "" {
		return b.prefix + "." + eventType
	}
	return eventType
}

// Publish writes e to the topic derived from e.Type.
// The partition key is set to e.Subject for ordered delivery per entity.
func (b *Bus) Publish(ctx context.Context, e events.Event) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("kafka: marshal: %w", err)
	}
	topic := b.topic(e.Type)
	if err := b.ensureTopicOnce(ctx, topic); err != nil {
		return err
	}
	return b.writer.WriteMessages(ctx, kafkago.Message{
		Topic: topic,
		Key:   []byte(e.Subject),
		Value: payload,
	})
}

// PublishBatch publishes all events using the shared writer in a single call.
func (b *Bus) PublishBatch(ctx context.Context, es []events.Event) error {
	msgs := make([]kafkago.Message, 0, len(es))
	for _, e := range es {
		payload, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("kafka: marshal: %w", err)
		}
		topic := b.topic(e.Type)
		if err := b.ensureTopicOnce(ctx, topic); err != nil {
			return err
		}
		msgs = append(msgs, kafkago.Message{
			Topic: topic,
			Key:   []byte(e.Subject),
			Value: payload,
		})
	}
	return b.writer.WriteMessages(ctx, msgs...)
}

// Subscribe starts one consumer-group reader per event type in sub.Patterns
// and delivers its events to sub.Handler.
//
// Each pattern must be an exact event type, read from that type's topic:
// "invoice.created" reads "myapp.invoice.created". Publish writes each event
// to its type's topic only, so no topic receives every event. A pattern with a
// wildcard (*, ?, [) and an empty Patterns, which mean "several types" and
// "every event" on the other adapters, are refused with an error rather than
// reading a topic nothing publishes to.
//
// Subscriptions with the same Group on the same topic share its partitions,
// each receiving part of the events: what replicas of one service want, and
// not what two handlers want. Subscribe returns an error when a subscription
// already running on this Bus reads one of the same topics in the same Group;
// give each handler its own Group, or raise Concurrency for more parallelism
// in one. The pair is free again once Cancel returns or ctx has ended.
// Subscriptions in other processes are not visible here.
//
// A Broadcast subscription is refused with an error: every reader here is a
// member of a consumer group.
func (b *Bus) Subscribe(ctx context.Context, sub events.Subscription) (events.Cancel, error) {
	if sub.Broadcast {
		return nil, fmt.Errorf("kafka: Broadcast subscriptions are not supported")
	}
	topics, err := b.subscriptionTopics(sub.Patterns)
	if err != nil {
		return nil, err
	}
	if sub.Concurrency <= 0 {
		sub.Concurrency = 1
	}
	if sub.MaxRetry <= 0 {
		sub.MaxRetry = 3
	}
	if sub.Backoff == nil {
		sub.Backoff = func(n int) time.Duration { return time.Duration(n) * time.Second }
	}
	if sub.Group == "" {
		sub.Group = "default"
	}
	release, err := b.hold(topics, sub.Group)
	if err != nil {
		return nil, err
	}

	cctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	// The last reader to close releases the hold, before its wg.Done, so the
	// pair is free by the time Cancel returns. Closing first lets the reader
	// leave the consumer group before a successor can join it.
	var running atomic.Int32
	running.Store(int32(len(topics)))

	for _, topic := range topics {
		r := b.newReader(kafkago.ReaderConfig{
			Brokers: b.brokers,
			GroupID: sub.Group,
			Topic:   topic,
			Dialer:  b.dialer,
		})
		wg.Go(func() {
			defer func() {
				_ = r.Close()
				if running.Add(-1) == 0 {
					release()
				}
			}()
			b.runConsumer(cctx, r, topic, sub)
		})
	}

	return func() {
		cancel()
		wg.Wait()
	}, nil
}

// subscriptionTopics returns the topics a subscription reads, one per distinct
// event type, or an error for patterns this adapter cannot serve. The
// wildcards are path.Match's, which the other adapters filter with.
func (b *Bus) subscriptionTopics(patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, errors.New("kafka: Subscribe needs Patterns: Kafka has no topic that receives every event, " +
			"so list the event types to read")
	}
	seen := make(map[string]bool, len(patterns))
	topics := make([]string, 0, len(patterns))
	for _, p := range patterns {
		if strings.ContainsAny(p, "*?[") {
			return nil, fmt.Errorf("kafka: pattern %q has a wildcard: Kafka reads one topic per event type "+
				"and has no topic that receives every event, so list the exact event types", p)
		}
		if t := b.topic(p); !seen[t] {
			seen[t] = true
			topics = append(topics, t)
		}
	}
	return topics, nil
}

// hold records that a subscription reads topics as group, or refuses when one
// already running on this Bus reads any of them in the same group: Kafka
// would split the partitions between the two, and each handler would see only
// part of the events. release frees the pairs.
func (b *Bus) hold(topics []string, group string) (release func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = make(map[string]bool)
	}
	for _, t := range topics {
		if b.held[t+"\x00"+group] {
			return nil, fmt.Errorf("kafka: a subscription on this Bus already reads topic %q as consumer group %q; "+
				"a second one in the same group would receive only part of its events, so give it its own Group",
				t, group)
		}
	}
	for _, t := range topics {
		b.held[t+"\x00"+group] = true
	}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, t := range topics {
			delete(b.held, t+"\x00"+group)
		}
	}, nil
}

func (b *Bus) runConsumer(ctx context.Context, r reader, topic string, sub events.Subscription) {
	drops := newDiscards()
	sem := make(chan struct{}, sub.Concurrency)
	var wg sync.WaitGroup

	// Commits are cumulative per partition, so a message may only be committed
	// once every earlier offset on its partition has finished — see
	// offsetTracker (audit EV-4).
	tracker := newOffsetTracker()
	commit := func(msg kafkago.Message) {
		if next, ok := tracker.complete(msg); ok {
			_ = r.CommitMessages(ctx, next)
		}
	}

	// A read loop retries forever — stopping would silently end consumption —
	// so the pacing is what keeps that affordable. The previous fixed
	// time.Sleep(time.Second) never grew, never jittered, and ignored ctx
	// (audit EV-13).
	var bo events.ReadBackoff

	for {
		msg, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return
			}
			attempt, delay, escalate := bo.Next()
			logReadFailure(topic, attempt, delay, escalate, err)
			if !bo.Wait(ctx, delay) {
				wg.Wait()
				return
			}
			continue
		}
		bo.Reset()

		// Tracked before any commit decision, including the skip paths below:
		// a skipped message still occupies an offset, and leaving it untracked
		// would put a permanent hole in its partition's sequence that every
		// later commit would wait behind.
		tracker.track(msg)

		// Skipped messages are committed, so a poison message cannot stall its
		// partition, and logged, so a producer that changed the envelope or a
		// foreign writer on the topic is visible rather than a consumer that
		// looks healthy while discarding everything.
		var e events.Event
		if err := json.Unmarshal(msg.Value, &e); err != nil {
			drops.undecodable.report("events: kafka message could not be decoded, discarding it",
				slog.String("topic", msg.Topic), slog.String("group", sub.Group),
				slog.Int("partition", msg.Partition), slog.Int64("offset", msg.Offset),
				slog.String("error", err.Error()))
			commit(msg)
			continue
		}
		if !slices.Contains(sub.Patterns, e.Type) {
			drops.foreign.report("events: kafka message does not match the subscription's patterns, discarding it",
				slog.String("topic", msg.Topic), slog.String("group", sub.Group),
				slog.Int("partition", msg.Partition), slog.Int64("offset", msg.Offset),
				slog.String("type", e.Type))
			commit(msg)
			continue
		}

		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() {
				<-sem
				wg.Done()
			}()
			if shouldCommit(events.DeliverWithRetry(ctx, b, sub, e), ctx.Err()) {
				commit(msg)
			}
		}()
	}
}

// shouldCommit decides whether a delivered message's offset is committed.
//
// It departs from the shared settle contract in one case, deliberately: an
// unsettled delivery on a consumer that keeps running is committed anyway.
// Kafka commits are cumulative, so a gap stalls every later commit on that
// partition and grows the tracker's pending map without bound (see
// offsetTracker) — an unbounded failure traded against one event whose
// dead-lettering had already failed too. Redis and NATS withhold here and let
// the broker redeliver, which their per-message acknowledgement allows and
// Kafka's offsets do not (audit C5).
//
// During shutdown there is no later commit to stall, so an unsettled delivery
// is withheld: the offset stays uncommitted and the event replays on restart
// rather than being destroyed by a shutdown between two attempts.
//
// This is a published delivery guarantee — see the adapter matrix in
// docs/src/advanced-topics/events-jobs.md — so a change here is a behaviour
// change rather than an implementation detail.
func shouldCommit(settled bool, ctxErr error) bool {
	return settled || ctxErr == nil
}

// logReadFailure reports a failed broker read. Before audit EV-13 this loop
// was entirely silent: a consumer that could not reach the broker looked
// identical to one with nothing to consume. escalate is true exactly once,
// when the backoff first reaches its ceiling, marking the point where a run of
// failures stopped being a blip — later retries stay at WARN so a long outage
// does not bury the logs in ERRORs.
func logReadFailure(topic string, attempt int, delay time.Duration, escalate bool, err error) {
	attrs := []any{
		slog.String("topic", topic),
		slog.Int("attempt", attempt),
		slog.Duration("retry_in", delay),
		slog.String("error", err.Error()),
	}
	if escalate {
		slog.Default().Error("events: kafka read failing persistently, consumer is not progressing", attrs...)
		return
	}
	slog.Default().Warn("events: kafka read failed, retrying", attrs...)
}

// Close closes the shared writer. Readers are closed per-subscription via Cancel.
func (b *Bus) Close() error { return b.writer.Close() }

// EnsureTopics creates the given topic names if they do not already exist.
// Call at startup before publishing to guarantee topics exist with the
// configured NumPartitions and ReplicationFactor.
func (b *Bus) EnsureTopics(ctx context.Context, types ...string) error {
	for _, t := range types {
		topic := b.topic(t)
		if err := b.createTopic(ctx, topic); err != nil {
			return err
		}
		b.ensuredTopics.Store(topic, struct{}{})
	}
	return nil
}

// ensureTopicOnce creates topic lazily the first time it is published to.
func (b *Bus) ensureTopicOnce(ctx context.Context, topic string) error {
	if _, ok := b.ensuredTopics.Load(topic); ok {
		return nil
	}
	if err := b.createTopic(ctx, topic); err != nil {
		return err
	}
	b.ensuredTopics.Store(topic, struct{}{})
	return nil
}

// createTopic opens a controller connection and creates the topic.
// Silently ignores "topic already exists" errors.
func (b *Bus) createTopic(ctx context.Context, topic string) error {
	if len(b.brokers) == 0 {
		return nil
	}
	// b.dialer, not the package-level DialContext: that one is plaintext and
	// unauthenticated, so on a TLS or SASL cluster topic creation failed while
	// publishing worked (audit EV-12).
	conn, err := b.dialer.DialContext(ctx, "tcp", b.brokers[0])
	if err != nil {
		return fmt.Errorf("kafka: dial: %w", err)
	}
	defer conn.Close()

	ctrl, err := conn.Controller()
	if err != nil {
		return fmt.Errorf("kafka: controller: %w", err)
	}
	ctrlConn, err := b.dialer.DialContext(ctx, "tcp", net.JoinHostPort(ctrl.Host, fmt.Sprint(ctrl.Port)))
	if err != nil {
		return fmt.Errorf("kafka: dial controller: %w", err)
	}
	defer ctrlConn.Close()

	err = ctrlConn.CreateTopics(kafkago.TopicConfig{
		Topic:             topic,
		NumPartitions:     b.cfg.NumPartitions,
		ReplicationFactor: b.cfg.ReplicationFactor,
	})
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("kafka: create topic %q: %w", topic, err)
	}
	return nil
}

// Package nats provides a NATS JetStream event bus adapter for maniflex events.
//
// Events are published to JetStream subjects derived from the event Type.
// Durable consumer groups map to JetStream durable consumers, providing
// at-least-once delivery with automatic retry and dead-letter support.
//
// # Consumer groups
//
// Subscription.Group becomes a JetStream queue group, so every replica running
// the same Group shares the work and each event is handled once by the group —
// the same meaning Group has in the Kafka and Redis adapters.
//
// A Subscription with Broadcast set uses an ordered consumer instead: one per
// subject, ephemeral, starting at the messages published after Subscribe,
// unacknowledged, and removed by the server once the subscription ends, so
// every broadcast subscription receives every message and none leaves a
// durable behind. nats.go recreates the consumer from where it left off if
// messages go missing or the connection drops.
//
// # Concurrency and backpressure
//
// Subscription.Concurrency bounds how many handlers run at once per
// subscription. Once those slots are taken the JetStream dispatch callback
// blocks rather than queueing the message behind them, which is how an async
// nats.go subscriber declines more work: the client buffers to its pending
// limits, and the messages already handed over stay unacked, so the consumer's
// MaxAckPending stops the server sending. Size Concurrency for the work, not
// for the arrival rate.
//
// This adapter does not set MaxAckPending or AckWait, so the server defaults
// apply to a durable it creates. To choose them, edit the durable on the server
// (`nats consumer edit`): it outlives the subscription, and the adapter binds to
// an existing durable as it is.
//
// # Durables and acknowledgement
//
// The adapter creates each durable itself and binds to it, so Cancel, Close
// and a replica going away leave it, with its acknowledgement position, on the
// server. nats.go deletes a consumer it created on Unsubscribe and Drain, which
// is what happened before. Remove a durable you no longer need with
// `nats consumer rm`.
//
// A message is acknowledged once its delivery settles, not when the handler
// starts. While the handler runs, the adapter reports progress every half
// AckWait, so the server does not redeliver the message to another member
// mid-run.
//
// # Durable names changed
//
// The durable consumer name is now "{group}-{subject}-{hash}". It was
// "{group}-{subject}", which was not unique: the rendering maps "." to "_" and
// ">" to "all", so "invoice.>" and "invoice.all" produced the same name, as did
// "a.b" and "a_b". A durable's filter subject is fixed when it is created, so
// the second of any colliding pair was refused with ErrSubjectMismatch.
//
// Both changes rename or reshape server-side state, so consumers created by an
// earlier version are not reused:
//
//   - The old durables still exist, holding their acknowledgement position, and
//     nothing consumes from them. Delete them once the new ones are running
//     (`nats consumer ls <stream>`, then `nats consumer rm`).
//   - New durables start at the stream's default delivery policy, so decide
//     whether a replay of retained events is acceptable before upgrading a
//     busy deployment, and drain the old consumers first if it is not.
package nats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	natsclient "github.com/nats-io/nats.go"

	"github.com/xaleel/maniflex/events"
)

// jsSubscription is the part of a live subscription this package uses.
type jsSubscription interface {
	Unsubscribe() error
}

// jsOps is the seam over the JetStream calls Subscribe makes.
//
// It exists to make the calls' arguments assertable. The durable name and the
// queue group are otherwise buried in nats.go's SubOpt values, whose only
// method is unexported — so from outside that package there is no way to read
// back what was requested, and the two things most worth testing here are
// exactly which durable name and which queue group were used.
type jsOps interface {
	// EnsureConsumer creates the durable push consumer for subject unless it
	// exists, and returns the stream holding it and its AckWait.
	EnsureConsumer(subject, queue, durable string) (stream string, ackWait time.Duration, err error)
	// Bind subscribes to an existing durable as a member of queue.
	Bind(stream, subject, queue, durable string, cb func(delivery)) (jsSubscription, error)
	// Ephemeral subscribes to subject through an ordered consumer that starts
	// at the next message published and takes no acknowledgements.
	Ephemeral(subject string, cb func(delivery)) (jsSubscription, error)
}

// delivery is the part of a JetStream message the dispatch uses, so a test can
// see what is acknowledged without a server.
type delivery interface {
	data() []byte
	subject() string
	// seq is the message's stream sequence, or 0 if it has none.
	seq() uint64
	ack() error
	inProgress() error
}

type natsDelivery struct{ m *natsclient.Msg }

func (d natsDelivery) data() []byte      { return d.m.Data }
func (d natsDelivery) subject() string   { return d.m.Subject }
func (d natsDelivery) ack() error        { return d.m.Ack() }
func (d natsDelivery) inProgress() error { return d.m.InProgress() }

func (d natsDelivery) seq() uint64 {
	if md, err := d.m.Metadata(); err == nil {
		return md.Sequence.Stream
	}
	return 0
}

// jetStreamOps is the production jsOps, backed by a real JetStreamContext.
type jetStreamOps struct {
	nc *natsclient.Conn
	js natsclient.JetStreamContext
	// stream is New's stream argument, used only when several streams hold a
	// subject; see streamFor.
	stream string
}

// streamFor returns the stream a consumer on subject belongs in: the one
// stream holding subject, or the Bus's own stream when several do.
//
// The lookup by subject comes first, as it did in nats.go, because New's
// stream argument went unused until several streams could hold a subject, so
// a wrong name in it went unnoticed and must keep working where it did. That
// lookup refuses unless exactly one stream holds the subject, and ">" (the
// pattern "*", which realtime.Hub subscribes with) is held by every stream on
// the server, so a second stream, even another application's, made every such
// Subscribe fail.
func (o jetStreamOps) streamFor(subject string) (string, error) {
	stream, err := o.js.StreamNameBySubject(subject)
	if !errors.Is(err, natsclient.ErrNoMatchingStream) {
		return stream, err
	}
	// The list's own errors are not reported, so a failed one reads as no
	// stream and the lookup's error stands.
	var holding []string
	if names := o.js.StreamNames(natsclient.StreamListFilter(subject)); names != nil {
		for name := range names {
			holding = append(holding, name)
		}
	}
	if slices.Contains(holding, o.stream) {
		return o.stream, nil
	}
	switch len(holding) {
	case 0:
		return "", err
	case 1:
		// Created since the lookup.
		return holding[0], nil
	}
	slices.Sort(holding)
	return "", fmt.Errorf("%w: streams %s all hold subject %q, and the Bus's stream %q is not one of them; "+
		"pass New the one to consume from", natsclient.ErrNoMatchingStream, strings.Join(holding, ", "), subject, o.stream)
}

// EnsureConsumer creates the consumer itself rather than letting
// QueueSubscribe do it: nats.go deletes a consumer it created on Unsubscribe
// and Drain, so Cancel and Close removed the durable and its acknowledgement
// position, and the replica that created it took it from every other replica
// bound to it (audit EVT-9).
//
// The config is the one nats.go gives a consumer it creates, so durables made
// by earlier versions are reused as they are.
func (o jetStreamOps) EnsureConsumer(subject, queue, durable string) (string, time.Duration, error) {
	stream, err := o.streamFor(subject)
	if err != nil {
		return "", 0, err
	}
	info, err := o.js.ConsumerInfo(stream, durable)
	if errors.Is(err, natsclient.ErrConsumerNotFound) {
		info, err = o.js.AddConsumer(stream, &natsclient.ConsumerConfig{
			Durable:        durable,
			DeliverSubject: o.nc.NewInbox(),
			DeliverGroup:   queue,
			FilterSubject:  subject,
			DeliverPolicy:  natsclient.DeliverAllPolicy,
			AckPolicy:      natsclient.AckExplicitPolicy,
			ReplayPolicy:   natsclient.ReplayInstantPolicy,
		})
		var apiErr *natsclient.APIError
		if errors.As(err, &apiErr) && (apiErr.ErrorCode == natsclient.JSErrCodeConsumerAlreadyExists ||
			apiErr.ErrorCode == natsclient.JSErrCodeConsumerNameExists) {
			// Another replica created it since the lookup.
			info, err = o.js.ConsumerInfo(stream, durable)
		}
	}
	if err != nil {
		return "", 0, err
	}
	return stream, info.Config.AckWait, nil
}

// Bind subscribes with ManualAck: without it nats.go acknowledges each message
// as soon as the callback returns, which is as soon as the handler goroutine
// starts, so a crash or a failed dead-letter lost the event.
func (o jetStreamOps) Bind(stream, subject, queue, durable string, cb func(delivery)) (jsSubscription, error) {
	ns, err := o.js.QueueSubscribe(subject, queue, func(m *natsclient.Msg) { cb(natsDelivery{m}) },
		natsclient.Bind(stream, durable),
		natsclient.ManualAck(),
		natsclient.AckExplicit(),
	)
	if err != nil {
		return nil, err
	}
	return ns, nil
}

// Ephemeral lets nats.go create the consumer, which it deletes on Unsubscribe
// and Drain: what a broadcast subscription wants, and what EnsureConsumer
// exists to avoid for a durable. The stream is passed rather than left to
// nats.go, whose own lookup refuses a subject that several streams hold.
func (o jetStreamOps) Ephemeral(subject string, cb func(delivery)) (jsSubscription, error) {
	stream, err := o.streamFor(subject)
	if err != nil {
		return nil, err
	}
	ns, err := o.js.Subscribe(subject, func(m *natsclient.Msg) { cb(natsDelivery{m}) },
		natsclient.BindStream(stream),
		natsclient.OrderedConsumer(),
		natsclient.DeliverNew(),
	)
	if err != nil {
		return nil, err
	}
	return ns, nil
}

// Bus is a NATS JetStream event bus.
type Bus struct {
	nc     *natsclient.Conn
	js     natsclient.JetStreamContext
	ops    jsOps
	stream string // JetStream stream name

	// held is the set of durables bound by running subscriptions, so a second
	// one in the same group on the same subject is refused.
	mu   sync.Mutex
	held map[string]bool
}

// New creates a NATS JetStream Bus. stream is the name of a JetStream stream
// that you must create yourself before using the bus — New does not create it
// (it only obtains a JetStreamContext). A subscription consumes from the one
// stream that holds its subject, and from stream when several do: every stream
// on the server holds ">", the subject of the pattern "*", which
// realtime.Hub subscribes with. Subject prefix uses dot notation: event
// Type "invoice.created" maps to subject "invoice.created" (subscribed as
// "invoice.>" for wildcard).
//
// Scope the stream to the real business subjects you publish — NOT ">". A ">"
// filter captures NATS system subjects too, so the server only accepts it with
// NoAck:true, which is incompatible with this adapter's AckExplicit consumers
// (at-least-once delivery). A consumer with a ">" filter still binds fine to a
// scoped stream.
//
//	js.AddStream(&nats.StreamConfig{
//	    Name:     "events",
//	    Subjects: []string{"invoice.>", "order.>"}, // your namespaces, not ">"
//	})
func New(nc *natsclient.Conn, stream string) (*Bus, error) {
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("nats: jetstream context: %w", err)
	}
	return &Bus{nc: nc, js: js, ops: jetStreamOps{nc: nc, js: js, stream: stream}, stream: stream}, nil
}

// Publish publishes e to the JetStream subject derived from e.Type.
func (b *Bus) Publish(_ context.Context, e events.Event) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("nats: marshal: %w", err)
	}
	if _, err := b.js.Publish(e.Type, payload); err != nil {
		return fmt.Errorf("nats: publish: %w", err)
	}
	return nil
}

// PublishBatch publishes all events in es. Each publish is independent.
func (b *Bus) PublishBatch(ctx context.Context, es []events.Event) error {
	for _, e := range es {
		if err := b.Publish(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// Subscribe binds a JetStream push consumer for each distinct subject in
// sub.Patterns and delivers matching events to sub.Handler. Pattern
// "invoice.*" maps to the subject filter "invoice.>", and "*" to ">".
//
// Each (Group, subject) pair has its own durable consumer, which the adapter
// creates if it does not exist and then binds to, so it outlives the
// subscription: Cancel, Close and a replica going away leave it, with its
// acknowledgement position, on the server, and the next Subscribe resumes from
// there. A durable created beforehand with the same name is used as it is.
//
// Subscriptions with the same Group on the same subject share its durable,
// each receiving part of the events: what replicas of one service want, and
// not what two handlers want. Subscribe returns an error when a subscription
// already running on this Bus uses the same durable; give each handler its own
// Group, or raise Concurrency for more parallelism in one. Subscriptions in
// other processes are not visible here.
//
// A message is acknowledged once its delivery settles (handled, dead-lettered
// or deliberately dropped). While the handler runs, the adapter tells the
// server every half AckWait that it is still working, so a slow handler is not
// redelivered to another member mid-run. An unsettled message is redelivered
// on AckWait.
//
// A Broadcast subscription has an ephemeral consumer per subject instead and
// acknowledges nothing; see the package documentation. It is never refused.
//
// The subscription stops when Cancel is called or ctx ends. Cancel returns once
// the in-flight handlers have, which see their context cancelled.
func (b *Bus) Subscribe(ctx context.Context, sub events.Subscription) (events.Cancel, error) {
	if sub.Concurrency <= 0 {
		sub.Concurrency = 1
	}
	if sub.MaxRetry <= 0 {
		sub.MaxRetry = 3
	}
	if sub.Backoff == nil {
		sub.Backoff = func(n int) time.Duration { return time.Duration(n) * time.Second }
	}
	if sub.Group == "" && !sub.Broadcast {
		sub.Group = "default"
	}
	if len(sub.Patterns) == 0 {
		sub.Patterns = []string{"*"}
	}

	// The queue group is what makes Group mean on NATS what it already means on
	// Kafka and Redis. A durable consumer with no deliver group accepts exactly
	// one bound subscription, so a second replica was refused outright with
	// "consumer is already bound to a subscription" (audit EV-15).
	queue := sanitise(sub.Group)

	// One consumer per distinct subject: "invoice.*" and "invoice.>" have the
	// same filter, and binding its durable twice would only add a member.
	var subjects, durables []string
	seen := make(map[string]bool, len(sub.Patterns))
	for _, pattern := range sub.Patterns {
		subject := patternToSubject(pattern)
		if !seen[subject] {
			seen[subject] = true
			subjects = append(subjects, subject)
			durables = append(durables, durableName(sub.Group, subject))
		}
	}
	release := func() {}
	if !sub.Broadcast {
		var err error
		if release, err = b.hold(durables, sub.Group); err != nil {
			return nil, err
		}
	}

	cctx, cancel := context.WithCancel(ctx)
	c := &consumer{
		bus:   b,
		sub:   sub,
		ctx:   cctx,
		sem:   make(chan struct{}, sub.Concurrency),
		drops: newDiscards(),
	}
	var (
		subs []jsSubscription
		once sync.Once
	)
	stop := func() {
		once.Do(func() {
			cancel()
			c.mu.Lock()
			c.stopped = true
			c.mu.Unlock()
			for _, s := range subs {
				_ = s.Unsubscribe()
			}
			c.handlers.Wait()
			release()
		})
	}

	open := func(subject, durable string) (jsSubscription, error) {
		if sub.Broadcast {
			return b.ops.Ephemeral(subject, func(d delivery) { c.dispatch(d, "", 0) })
		}
		stream, ackWait, err := b.ops.EnsureConsumer(subject, queue, durable)
		if err != nil {
			return nil, err
		}
		return b.ops.Bind(stream, subject, queue, durable, func(d delivery) {
			c.dispatch(d, durable, ackWait)
		})
	}
	for i, subject := range subjects {
		ns, err := open(subject, durables[i])
		if err != nil {
			stop()
			return nil, fmt.Errorf("nats: subscribe %q: %w", subject, err)
		}
		subs = append(subs, ns)
	}

	// Registered last, so a ctx that has already ended stops a subscription
	// whose every member is in subs.
	context.AfterFunc(cctx, stop)
	return stop, nil
}

// hold records that a subscription binds durables, or refuses when one already
// running on this Bus binds any of them: the two would split the durable's
// messages, and each handler would see only part of the events. release frees
// them.
func (b *Bus) hold(durables []string, group string) (release func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = make(map[string]bool)
	}
	for _, d := range durables {
		if b.held[d] {
			return nil, fmt.Errorf("nats: a subscription on this Bus already binds durable consumer %q (group %q); "+
				"a second one in the same group would receive only part of its events, so give it its own Group",
				d, group)
		}
	}
	for _, d := range durables {
		b.held[d] = true
	}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, d := range durables {
			delete(b.held, d)
		}
	}, nil
}

// consumer is one Subscribe call's delivery state, shared by its subjects.
type consumer struct {
	bus   *Bus
	sub   events.Subscription
	ctx   context.Context
	sem   chan struct{}
	drops *discards

	// stopped is set under mu before handlers is waited on, so no handler is
	// added once the wait has begun.
	mu       sync.Mutex
	stopped  bool
	handlers sync.WaitGroup
}

// dispatch is the JetStream callback. nats.go calls it serially, one goroutine
// per subject.
func (c *consumer) dispatch(d delivery, durable string, ackWait time.Duration) {
	// Skipped messages are acknowledged, so they are not redelivered forever,
	// and logged, so a producer that changed the envelope or a foreign writer
	// on the subject is visible rather than a consumer that looks healthy while
	// discarding everything.
	var e events.Event
	if err := json.Unmarshal(d.data(), &e); err != nil {
		c.drops.undecodable.report("events: nats message could not be decoded, discarding it",
			slog.String("subject", d.subject()), slog.String("group", c.sub.Group),
			slog.String("durable", durable), slog.Uint64("stream_seq", d.seq()),
			slog.String("error", err.Error()))
		c.ack(d)
		return
	}
	if !matchesAny(c.sub.Patterns, e.Type) {
		c.drops.foreign.report("events: nats message does not match the subscription's patterns, discarding it",
			slog.String("subject", d.subject()), slog.String("group", c.sub.Group),
			slog.String("durable", durable), slog.Uint64("stream_seq", d.seq()),
			slog.String("type", e.Type))
		c.ack(d)
		return
	}
	// Take the slot before spawning, never inside the goroutine. Blocking here
	// is how an async subscriber declines more work; and because the message
	// stays unacked while we wait, the consumer's MaxAckPending eventually
	// stops the server sending too. Spawning first bounded only how many
	// handlers *ran* — every message past the limit became a goroutine parked
	// on the semaphore holding its own decoded event, and nothing capped how
	// many of those accumulated (audit C3). events/redis and the in-process bus
	// already take the slot first.
	select {
	case c.sem <- struct{}{}:
	case <-c.ctx.Done():
		// Cancelled while waiting. Return without acking, so the message is
		// redelivered rather than dropped. Waiting on a slot that will never
		// free would wedge this subscription's delivery goroutine for the life
		// of the process.
		return
	}
	c.mu.Lock()
	if c.stopped || c.ctx.Err() != nil {
		c.mu.Unlock()
		<-c.sem
		return
	}
	c.handlers.Add(1)
	c.mu.Unlock()

	go func() {
		defer func() {
			<-c.sem
			c.handlers.Done()
		}()
		stopKeepAlive := keepAlive(d, ackWait)
		settled := events.DeliverWithRetry(c.ctx, c.bus, c.sub, e)
		stopKeepAlive()
		// Acknowledge only what was settled; an unacked message comes back on
		// AckWait rather than being lost (audit C5).
		if settled {
			c.ack(d)
		}
	}()
}

// ack acknowledges d, unless the subscription is a broadcast one, whose
// ordered consumer takes no acknowledgements.
func (c *consumer) ack(d delivery) {
	if !c.sub.Broadcast {
		_ = d.ack()
	}
}

// defaultAckWait is the server's AckWait when a consumer does not set one.
const defaultAckWait = 30 * time.Second

// keepAlive reports d as in progress every half ackWait until stop is called,
// which resets the server's redelivery timer: a handler that runs, or waits
// between retries, past AckWait would otherwise be redelivered to another
// member while it is still running. stop returns once no more reports can be
// sent, so none follows the acknowledgement.
func keepAlive(d delivery, ackWait time.Duration) (stop func()) {
	if ackWait <= 0 {
		ackWait = defaultAckWait
	}
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(ackWait / 2)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_ = d.inProgress()
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// Close drains the NATS connection and waits for the drain to finish, at most
// the connection's DrainTimeout, after which nats.go closes it regardless.
// Draining stops the subscriptions taking messages, hands the ones already
// received to their handlers, and flushes pending acknowledgements and
// publishes. It used to close the connection straight after starting the drain,
// which cut it short. A handler still running when the connection closes cannot
// acknowledge, so its message is redelivered; Cancel the subscription first to
// wait for it. Durables are left on the server.
func (b *Bus) Close() error {
	closed := b.nc.StatusChanged(natsclient.CLOSED)
	defer b.nc.RemoveStatusListener(closed)
	if err := b.nc.Drain(); err != nil {
		b.nc.Close()
		return nil
	}
	wait := b.nc.Opts.DrainTimeout
	if wait <= 0 {
		wait = natsclient.DefaultDrainTimeout
	}
	select {
	case <-closed:
	case <-time.After(wait + time.Second):
		b.nc.Close()
	}
	return nil
}

// patternToSubject converts a glob pattern to a JetStream subject filter.
// "*" → ">", "invoice.*" → "invoice.*", "invoice.created" → "invoice.created".
func patternToSubject(pattern string) string {
	if pattern == "*" {
		return ">"
	}
	// Replace trailing ".*" with ".>" for JetStream multi-level wildcard.
	if strings.HasSuffix(pattern, ".*") {
		return pattern[:len(pattern)-1] + ">"
	}
	return pattern
}

// maxReadableLen bounds the human-readable half of a durable name. The hash
// suffix is what guarantees uniqueness, so truncating the readable half costs
// legibility and nothing else.
const maxReadableLen = 40

// durableName builds the JetStream durable consumer name for one (group,
// subject) pair.
//
// The readable half is for whoever runs `nats consumer ls`; the hash is what
// makes the name unique. Both halves are needed: sanitise is many-to-one — it
// maps "." to "_" and ">" to "all", so the distinct subjects "invoice.>" and
// "invoice.all" both render as "invoice_all", as do "a.b" and "a_b" — and two
// subscriptions that collided got the second one refused by the server with
// ErrSubjectMismatch, because a durable's filter subject is fixed at creation
// (audit EV-15).
//
// The hash covers the group as well as the subject, since groups sanitise just
// as lossily as subjects do.
func durableName(group, subject string) string {
	// NUL separates the fields so that ("a", "b.c") and ("a.b", "c") cannot
	// hash to the same digest: it cannot occur in either input.
	sum := sha256.Sum256([]byte(group + "\x00" + subject))

	readable := sanitise(group) + "-" + sanitise(subject)
	if len(readable) > maxReadableLen {
		readable = readable[:maxReadableLen]
	}
	return readable + "-" + hex.EncodeToString(sum[:4])
}

// sanitise renders s for the readable half of a durable name.
//
// NATS rejects ".", "*" and ">" in durable and queue-group names. The wildcards
// are spelled out rather than dropped so the common case stays legible, and
// everything else outside [A-Za-z0-9_-] becomes "_" — the previous version
// replaced only three characters, which left any other invalid byte to be
// rejected by the server at Subscribe.
//
// This is deliberately lossy. Callers must not use it alone to identify a
// subject; see durableName.
func sanitise(s string) string {
	s = strings.NewReplacer(">", "all", "*", "any").Replace(s)

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func matchesAny(patterns []string, eventType string) bool {
	for _, p := range patterns {
		if p == "*" {
			return true
		}
		if ok, _ := path.Match(p, eventType); ok {
			return true
		}
	}
	return false
}

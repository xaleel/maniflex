// Package rabbitmq provides an AMQP 0.9.1 (RabbitMQ) event bus adapter for maniflex events.
//
// # Architecture
//
// RabbitMQ is queue-based, not log-based. Once a message is acknowledged, it is gone;
// there is no offset-rewind or replay. This is a fundamental difference from the
// streaming brokers (Redis, NATS, Kafka).
//
// Mapping:
//   - Publish uses a topic exchange. The routing key is set to event.Type
//     (e.g. "invoice.created"), matching the pattern directly.
//   - Subscribe.Group becomes a named durable queue, "<Prefix>.<Group>", with
//     competing consumers. A second subscription in the same Group on one Bus is
//     refused: the two would share the queue and each receive part of it.
//   - A Subscription with Broadcast set has a queue of its own instead,
//     server-named, exclusive to its connection and deleted with its channel,
//     so every broadcast subscription receives every event and none leaves a
//     queue behind. A reconnect declares a new one, so events published while
//     it is down do not reach it.
//   - Pattern matching ("invoice.*") becomes a topic-exchange binding with the
//     routing key pattern as the binding key.
//
// # Replay warning
//
// RabbitMQ does NOT provide replay. Teams that need replay should pair this adapter
// with events/outbox (which keeps the durable log in the application DB) or choose
// a streaming broker (Redis Streams, NATS JetStream, Kafka).
//
// # Reconnection
//
// amqp091-go connections do not self-heal, so recovering from a drop means
// dialing a new one — which the bus can only do if it owns the connection.
// Which constructor you use decides that:
//
//   - NewWithDialer redials and rebuilds. A dropped subscription re-declares its
//     exchange, queue, bindings and prefetch on a fresh channel and resumes,
//     paced by Options.ReconnectBackoff. Prefer this for anything long-running.
//   - New takes a *amqp.Connection you own and cannot replace it. A drop ends
//     every subscription on it for the life of the process — the app keeps
//     serving while the queue silently stops being consumed. The death is made
//     loud instead: an ERROR naming the queue, and Options.OnSubscriptionClosed
//     so you can alert or rebuild the bus yourself.
//
// A drop is redialed once, however many subscriptions it ends: the first to
// notice dials, and the rest rebuild on that connection. A subscription whose
// channel closed while the connection stayed up (a deleted queue, a channel
// error) reopens on the same connection rather than redialing it, which would
// end every other subscription's channel too. A bus that only publishes is
// redialed in the background when a Publish finds its connection gone.
//
// Close stops every subscription quietly: no reconnect, no ERROR, no
// OnSubscriptionClosed. Publish and Subscribe then return ErrBusClosed.
//
// Unacknowledged messages are requeued by the broker when the channel closes,
// so a rebuild resumes from them rather than losing them.
package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/xaleel/maniflex/events"
)

// defaultPrefix names the exchange and queues when Options.Prefix is empty:
// "maniflex.events" and "maniflex.<Group>", the names the bus has always used.
const defaultPrefix = "maniflex"

// ErrBusClosed is returned by Publish and Subscribe after Close.
var ErrBusClosed = errors.New("rabbitmq: bus is closed")

// defaultConfirmTimeout bounds the wait for a broker confirm, so a wedged or
// unreachable broker fails the publish instead of blocking the caller forever.
const defaultConfirmTimeout = 5 * time.Second

// Options customises the Bus. All fields are optional.
type Options struct {
	// Prefix names what the bus declares: the exchange "<Prefix>.events" and a
	// queue "<Prefix>.<Group>" per subscription group. Default: "maniflex".
	//
	// Services that share a vhost but not their events need different
	// prefixes. With the same one they publish to one exchange and, for the same
	// Group, consume one queue, each receiving part of the other's events.
	Prefix string

	// OnSubscriptionClosed is called when a subscription stops for a reason
	// other than its Cancel or the bus's Close — a connection or channel drop,
	// or the queue being deleted from under it.
	//
	// It fires only on a bus built by New, which cannot redial a connection it
	// does not own: without this callback a drop leaves the subscription dead
	// while the process keeps running and looking healthy. Use it to alert, or
	// to tear down and re-Subscribe on a fresh connection.
	//
	// A bus built by NewWithDialer rebuilds the subscription instead, so this is
	// never called there — the reconnect attempts are logged.
	//
	// It is called once per subscription, from the subscription's own goroutine.
	OnSubscriptionClosed func(queue string, err error)

	// ConfirmTimeout bounds how long Publish waits for the broker to confirm a
	// message. Default: 5s.
	ConfirmTimeout time.Duration

	// Prefetch is how many unacknowledged messages the broker may have
	// outstanding on a subscription's channel. Default: the subscription's
	// Concurrency, so a worker is never holding more than one message.
	//
	// Raise it to keep workers fed when handlers are fast and the round trip to
	// the broker is not; the cost is that many more messages in flight, which
	// are redelivered if the consumer dies. There is deliberately no
	// "unlimited": without a Qos the broker pushes the whole queue at one
	// consumer, which is memory the process never agreed to spend.
	Prefetch int

	// ReconnectBackoff paces the redial attempts after a subscription's channel
	// drops, and the background redial a Publish starts when it finds the
	// connection gone. Applies only to a bus built by NewWithDialer; the zero
	// value uses the shared defaults in events.ReadBackoff.
	ReconnectBackoff events.ReadBackoff
}

// Bus is an AMQP 0.9.1 event bus.
type Bus struct {
	// connMu guards conn on its own, not under mu: reopenPublishChannel holds
	// mu while opening a channel, which has to read conn, so one mutex for both
	// would deadlock the reconnect path.
	connMu sync.RWMutex
	conn   connection
	// redialMu serialises reconnect, so the subscriptions one drop ends dial
	// once between them.
	redialMu sync.Mutex

	opts  Options
	mu    sync.Mutex
	pubCh *amqp.Channel // shared publish channel (lazy-opened, re-opened on error)

	// closed is set by Close. It is written under runningMu, so a Subscribe
	// that checked it there cannot register after Close has stopped the rest.
	closed atomic.Bool

	// runningMu guards running and redialStop.
	runningMu sync.Mutex
	// running holds every live subscription with the cancel that stops it.
	// Subscribe refuses a group whose queue one of them consumes, and Close
	// cancels them all before closing the connection, so none of them reads
	// that as a drop.
	running map[*subscription]context.CancelFunc
	// redialStop ends the background redial a Publish started, while one runs.
	redialStop context.CancelFunc

	// newConsumer opens the channel a subscription consumes on. Nil means the
	// real AMQP channel; tests substitute a fake, which is the only way to
	// reach the delivery, ack, and shutdown paths without a broker.
	newConsumer func(conn connection) (consumerChannel, error)

	// dial redials the broker. Non-nil exactly when this bus owns its
	// connection, which is what licenses it to rebuild a dropped subscription:
	// a connection handed to New belongs to the caller and cannot be replaced
	// from here.
	dial func() (connection, error)
}

// connection is the part of an AMQP connection the bus uses. *amqp.Connection
// is the production one; tests substitute fakes whose channels close with
// them, the only way to model a redial ending the channels on the connection
// it replaced.
type connection interface {
	Channel() (*amqp.Channel, error)
	IsClosed() bool
	Close() error
}

// consumerChannel is the set of AMQP operations one subscription performs on
// its channel. It exists so the delivery loop can be driven by a fake, the way
// events/redis drives its consumer through streamOps.
type consumerChannel interface {
	ExchangeDeclare(exchange string) error
	QueueDeclare(queue string) error
	// QueueDeclareTemporary declares a server-named queue that only this
	// connection can use and that is deleted once its consumer goes, and
	// returns its name.
	QueueDeclareTemporary() (string, error)
	QueueBind(queue, bindingKey, exchange string) error
	Qos(prefetch int) error
	Consume(queue string) (<-chan amqp.Delivery, error)
	NotifyClose() <-chan *amqp.Error
	Close() error
}

// amqpConsumerChannel is the production consumerChannel, over a real channel.
type amqpConsumerChannel struct{ ch *amqp.Channel }

func (a amqpConsumerChannel) ExchangeDeclare(exchange string) error {
	return declareExchange(a.ch, exchange)
}

func (a amqpConsumerChannel) QueueDeclare(queue string) error {
	_, err := a.ch.QueueDeclare(queue, true, false, false, false, nil)
	return err
}

func (a amqpConsumerChannel) QueueDeclareTemporary() (string, error) {
	q, err := a.ch.QueueDeclare("", false, true, true, false, nil)
	return q.Name, err
}

func (a amqpConsumerChannel) QueueBind(queue, bindingKey, exchange string) error {
	return a.ch.QueueBind(queue, bindingKey, exchange, false, nil)
}

// Qos applies per consumer rather than per channel (global=false): the bound
// belongs to this subscription, not to whatever else shares the connection.
func (a amqpConsumerChannel) Qos(prefetch int) error {
	return a.ch.Qos(prefetch, 0, false)
}

func (a amqpConsumerChannel) Consume(queue string) (<-chan amqp.Delivery, error) {
	return a.ch.Consume(queue, "", false, false, false, false, nil)
}

func (a amqpConsumerChannel) NotifyClose() <-chan *amqp.Error {
	return a.ch.NotifyClose(make(chan *amqp.Error, 1))
}

func (a amqpConsumerChannel) Close() error { return a.ch.Close() }

// openConsumer returns the channel a subscription will consume on, opened on
// conn.
func (b *Bus) openConsumer(conn connection) (consumerChannel, error) {
	if b.newConsumer != nil {
		return b.newConsumer(conn)
	}
	ch, err := channelOn(conn)
	if err != nil {
		return nil, err
	}
	return amqpConsumerChannel{ch: ch}, nil
}

// New creates a RabbitMQ Bus from an existing AMQP connection.
// The topic exchange "<Prefix>.events" ("maniflex.events" unless
// Options.Prefix says otherwise) is declared as durable on first use.
//
// The publish channel runs in confirm mode, so Publish reports whether the
// broker actually took responsibility for the message rather than only whether
// it was written to a socket.
func New(conn *amqp.Connection, opts ...Options) (*Bus, error) {
	b := &Bus{}
	if conn != nil {
		// Not assigned when nil: a nil *amqp.Connection in the interface would
		// read as a connection and be dereferenced, instead of reported missing.
		b.conn = conn
	}
	if len(opts) > 0 {
		b.opts = opts[0]
	}
	if b.opts.ConfirmTimeout <= 0 {
		b.opts.ConfirmTimeout = defaultConfirmTimeout
	}
	ch, err := b.openPublishChannel()
	if err != nil {
		return nil, err
	}
	if err := declareExchange(ch, b.exchange()); err != nil {
		ch.Close()
		return nil, err
	}
	b.pubCh = ch
	return b, nil
}

// NewWithDialer creates a Bus that owns its connection, and therefore rebuilds
// a subscription whose channel drops instead of reporting it dead.
//
// dial is called once now and again on every reconnect, so it must return a
// fresh connection each time — typically a closure over amqp.Dial and your URL.
// Close closes the connection the bus is currently holding.
//
//	bus, err := rabbitmq.NewWithDialer(func() (*amqp.Connection, error) {
//	    return amqp.Dial(os.Getenv("AMQP_URL"))
//	})
//
// Prefer this over New for anything long-running. amqp091-go connections do not
// self-heal, so a bus built by New stops consuming for the life of the process
// the first time its connection drops.
func NewWithDialer(dial func() (*amqp.Connection, error), opts ...Options) (*Bus, error) {
	if dial == nil {
		return nil, fmt.Errorf("rabbitmq: NewWithDialer needs a dialer")
	}
	conn, err := dial()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: dial: %w", err)
	}
	b, err := New(conn, opts...)
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, err
	}
	b.dial = ownDialer(dial)
	return b, nil
}

// ownDialer adapts the caller's dialer to the bus's connection type. A nil
// connection is turned into an error: stored in the interface it would read as
// a connection and be dereferenced.
func ownDialer(dial func() (*amqp.Connection, error)) func() (connection, error) {
	return func() (connection, error) {
		conn, err := dial()
		if err != nil {
			return nil, err
		}
		if conn == nil {
			return nil, errors.New("the dialer returned no connection")
		}
		return conn, nil
	}
}

// reconnect returns a connection to rebuild on: the bus's current one while it
// is open, otherwise a new one it dials and installs.
//
// Every subscription a drop ends calls this, one at a time, so the first
// dials and the rest find its connection open. Each used to dial its own and
// close the one before, ending the channels the others had just opened there,
// so they redialed each other for as long as the process ran.
//
// amqp091-go marks a connection closed before it closes its channels, so one
// that is still open means the drop was the channel's alone (a deleted queue,
// a channel error). It is reused: replacing it would end every other
// subscription's channel and the publish channel for nothing.
func (b *Bus) reconnect() (connection, error) {
	b.redialMu.Lock()
	defer b.redialMu.Unlock()

	if b.closed.Load() {
		return nil, ErrBusClosed
	}
	if conn := b.currentConn(); conn != nil && !conn.IsClosed() {
		return conn, nil
	}
	if b.dial == nil {
		return nil, fmt.Errorf("rabbitmq: this bus does not own its connection")
	}
	next, err := b.dial()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: dial: %w", err)
	}

	b.connMu.Lock()
	if b.closed.Load() {
		// Close ran while dialing and closed the connection it found, which
		// was not this one. Installing it would reconnect a closed bus.
		b.connMu.Unlock()
		next.Close()
		return nil, ErrBusClosed
	}
	b.conn = next
	b.connMu.Unlock()

	// The publish channel belonged to the old connection and died with it, so
	// a reconnect that only restored consumers would leave Publish failing for
	// ever against a channel that can never recover.
	b.reopenPublishChannel()
	return next, nil
}

// currentConn returns the connection the bus is holding, which reconnect
// replaces.
func (b *Bus) currentConn() connection {
	b.connMu.RLock()
	defer b.connMu.RUnlock()
	return b.conn
}

// exchange is the topic exchange this bus publishes to and binds queues on.
func (b *Bus) exchange() string { return b.prefix() + ".events" }

// queueName is the durable queue a subscription group consumes.
func (b *Bus) queueName(group string) string { return b.prefix() + "." + group }

func (b *Bus) prefix() string {
	if b.opts.Prefix != "" {
		return b.opts.Prefix
	}
	return defaultPrefix
}

// Publish routes e to the topic exchange with routing key = e.Type. After
// Close it returns ErrBusClosed.
func (b *Bus) Publish(ctx context.Context, e events.Event) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("rabbitmq: marshal: %w", err)
	}

	b.mu.Lock()
	ch := b.pubCh
	b.mu.Unlock()
	if ch == nil {
		// Only Close leaves it nil. Publishing on it panicked, which mattered
		// because events.Emit publishes from background goroutines that a
		// shutdown may still be draining.
		return ErrBusClosed
	}

	conf, err := ch.PublishWithDeferredConfirmWithContext(ctx, b.exchange(), e.Type, false, false,
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			MessageId:    e.ID,
			Timestamp:    e.Time,
			Body:         payload,
		})
	if err != nil {
		if b.closed.Load() {
			return fmt.Errorf("rabbitmq: publish: %w", ErrBusClosed)
		}
		b.recoverPublishing()
		return fmt.Errorf("rabbitmq: publish: %w", err)
	}

	// Writing to the socket is not delivery. Without waiting for the confirm,
	// Publish returned nil for a message the broker never persisted — an
	// unroutable event, a full disk, a node failing mid-write all looked like
	// success, and the event was gone with nothing to retry from (audit EV-5).
	wctx, cancel := context.WithTimeout(ctx, b.opts.ConfirmTimeout)
	defer cancel()
	acked, err := conf.WaitContext(wctx)
	switch {
	case err != nil:
		// Timed out or the caller's context ended: the broker's answer is
		// unknown, so the message may or may not be stored. Reported as a
		// failure because the safe reading of "unknown" is "not delivered" —
		// a redelivery is a duplicate, which dedupe handles, while assuming
		// success loses the event outright.
		if b.closed.Load() {
			return fmt.Errorf("rabbitmq: publish confirm for %s: %w", e.ID, ErrBusClosed)
		}
		b.recoverPublishing()
		return fmt.Errorf("rabbitmq: publish confirm for %s: %w", e.ID, err)
	case !acked:
		// The broker explicitly refused responsibility for the message.
		return fmt.Errorf("rabbitmq: broker nacked event %s (type %s)", e.ID, e.Type)
	}
	return nil
}

// reopenPublishChannel replaces the shared publish channel after an error on it.
// A channel is closed by the broker on any protocol error, so the next publish
// on it would fail too.
func (b *Bus) reopenPublishChannel() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed.Load() {
		// Close sets the flag before taking mu, so a reopen that gets here
		// first is closed with the rest, and one that gets here after stops.
		return
	}
	newCh, err := b.openPublishChannel()
	if err != nil {
		// Leave the old channel in place: the next publish fails against it and
		// tries again from here. Replacing it with nil would panic instead.
		slog.Default().Error("rabbitmq: could not reopen publish channel",
			slog.String("error", err.Error()))
		return
	}
	if b.pubCh != nil {
		b.pubCh.Close()
	}
	b.pubCh = newCh
}

// recoverPublishing restores publishing after a failed publish. A channel on a
// live connection is reopened at once, as before. If the connection itself is
// gone and this bus owns it, a background redial starts instead: a bus that
// only publishes has no subscription to redial for it, and every Publish used
// to fail against the dead connection until the process restarted.
//
// The failed Publish does not wait for it. One runs at a time, paced by
// Options.ReconnectBackoff, until it succeeds, a subscription redials first,
// or Close.
func (b *Bus) recoverPublishing() {
	conn := b.currentConn()
	if b.dial == nil || (conn != nil && !conn.IsClosed()) {
		b.reopenPublishChannel()
		return
	}

	b.runningMu.Lock()
	if b.closed.Load() || b.redialStop != nil {
		b.runningMu.Unlock()
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	b.redialStop = stop
	b.runningMu.Unlock()

	go func() {
		defer func() {
			b.runningMu.Lock()
			b.redialStop = nil
			b.runningMu.Unlock()
			stop()
		}()
		backoff := b.opts.ReconnectBackoff
		for {
			// reconnect reopens the publish channel when it dials, and returns
			// without dialing when a subscription already has.
			_, err := b.reconnect()
			if err == nil || errors.Is(err, ErrBusClosed) {
				return
			}
			attempt, delay, escalate := backoff.Next()
			logReconnectFailure("rabbitmq: publishing still down after repeated reconnects",
				slog.String("channel", "publish"),
				"Publish fails until the broker is reachable again", attempt, escalate, err)
			if !backoff.Wait(ctx, delay) {
				return
			}
		}
	}()
}

// PublishBatch publishes all events in es sequentially on the shared channel.
func (b *Bus) PublishBatch(ctx context.Context, es []events.Event) error {
	for _, e := range es {
		if err := b.Publish(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// Subscribe declares a durable queue bound to the exchange with each pattern
// as the binding key, then starts competing consumers for sub.Group.
//
// Pattern "invoice.*" binds to routing keys matching that AMQP topic pattern.
// Pattern "*" binds to "#" (all routing keys).
//
// It returns an error if another subscription on this Bus is running in the
// same Group, which would consume the same queue, and ErrBusClosed after
// Close. A Broadcast subscription declares a temporary queue of its own
// instead, so it is never refused; see the package documentation. The
// subscription stops when Cancel is called, when ctx ends, or at Close.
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

	// A durable queue per consumer group, or a temporary one per session.
	s := &subscription{Subscription: sub, drops: newDiscards()}
	if !sub.Broadcast {
		s.durable = b.queueName(sub.Group)
		s.queue = s.durable
	}

	cctx, cancel := context.WithCancel(ctx)
	if err := b.hold(s, cancel); err != nil {
		cancel()
		return nil, err
	}

	// The first attempt is the caller's to see: a queue that cannot be declared
	// or bound is a configuration error, and reporting it as a failed Subscribe
	// is more useful than retrying it forever in the background.
	ch, deliveries, err := b.openSubscription(b.currentConn(), s)
	if err != nil {
		b.release(s)
		cancel()
		return nil, err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer b.release(s)
		defer cancel()
		b.consume(cctx, s, ch, deliveries)
	}()

	// Cancel waits for the loop, not merely for the handlers: with reconnection
	// the loop can be between attempts, and returning early would leave it to
	// open a channel after the caller believed the subscription was gone.
	return func() {
		cancel()
		<-done
	}, nil
}

// subscription is what one Subscribe call fixes for every session its loop
// runs.
type subscription struct {
	events.Subscription
	// durable is the queue of a group subscription, the same in every
	// session. Empty for a Broadcast one.
	durable string
	// queue is the queue the current session consumes: durable, or the
	// temporary queue a Broadcast subscription declared for it. Only the
	// subscription's own loop changes it.
	queue string
	drops *discards
}

// hold registers s as running, or refuses it when it is a group subscription
// whose queue another one consumes. Two consumers on one queue take turns at
// its messages, so each would see part of the events and acknowledge the rest
// away as not its own. stop is what Close cancels.
func (b *Bus) hold(s *subscription, stop context.CancelFunc) error {
	b.runningMu.Lock()
	defer b.runningMu.Unlock()
	if b.closed.Load() {
		return ErrBusClosed
	}
	if s.durable != "" {
		for other := range b.running {
			if other.durable == s.durable {
				return fmt.Errorf("rabbitmq: a subscription on this Bus already consumes queue %q (group %q); "+
					"a second one would receive only part of its events, so give it its own Group", s.durable, s.Group)
			}
		}
	}
	if b.running == nil {
		b.running = make(map[*subscription]context.CancelFunc)
	}
	b.running[s] = stop
	return nil
}

// release unregisters a subscription registered by hold.
func (b *Bus) release(s *subscription) {
	b.runningMu.Lock()
	defer b.runningMu.Unlock()
	delete(b.running, s)
}

// openSubscription opens a channel on conn and gets it consuming: exchange,
// queue, bindings, prefetch bound and Consume, in the order consumeDurable or
// consumeTemporary gives. Every reconnect repeats the whole sequence, because
// a fresh channel knows none of it.
func (b *Bus) openSubscription(conn connection, s *subscription) (consumerChannel, <-chan amqp.Delivery, error) {
	ch, err := b.openConsumer(conn)
	if err != nil {
		return nil, nil, err
	}
	if err := ch.ExchangeDeclare(b.exchange()); err != nil {
		ch.Close()
		return nil, nil, err
	}
	var deliveries <-chan amqp.Delivery
	if s.Broadcast {
		deliveries, err = b.consumeTemporary(ch, s)
	} else {
		deliveries, err = b.consumeDurable(ch, s)
	}
	if err != nil {
		ch.Close()
		return nil, nil, err
	}
	return ch, deliveries, nil
}

// consumeDurable declares the group's queue, binds it and consumes it.
func (b *Bus) consumeDurable(ch consumerChannel, s *subscription) (<-chan amqp.Delivery, error) {
	if err := ch.QueueDeclare(s.durable); err != nil {
		return nil, fmt.Errorf("rabbitmq: declare queue: %w", err)
	}
	s.queue = s.durable
	if err := b.bind(ch, s); err != nil {
		return nil, err
	}
	if err := b.setPrefetch(ch, s); err != nil {
		return nil, err
	}
	return startConsuming(ch, s.queue)
}

// consumeTemporary declares a queue for this session and consumes it before
// binding it. RabbitMQ deletes an auto-delete queue when its last consumer
// goes, but never one that has had none: bound first, a queue whose later
// bind, prefetch or Consume failed stayed on the broker, bound to the patterns
// bound so far and filling with their events, until the connection closed,
// and each failed reconnect attempt left another. Consuming first, closing
// the channel takes the consumer, and so the queue, with it. A failed Consume
// still leaves the queue, unbound and empty, until the connection closes.
func (b *Bus) consumeTemporary(ch consumerChannel, s *subscription) (<-chan amqp.Delivery, error) {
	if err := b.setPrefetch(ch, s); err != nil {
		return nil, err
	}
	queue, err := ch.QueueDeclareTemporary()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: declare queue: %w", err)
	}
	s.queue = queue
	deliveries, err := startConsuming(ch, s.queue)
	if err != nil {
		return nil, err
	}
	if err := b.bind(ch, s); err != nil {
		return nil, err
	}
	return deliveries, nil
}

func (b *Bus) bind(ch consumerChannel, s *subscription) error {
	for _, pattern := range s.Patterns {
		bindKey := patternToBindingKey(pattern)
		if err := ch.QueueBind(s.queue, bindKey, b.exchange()); err != nil {
			return fmt.Errorf("rabbitmq: bind %q: %w", bindKey, err)
		}
	}
	return nil
}

// setPrefetch bounds what the broker may push at the consumer Consume starts
// next. Without it prefetch is unlimited: the broker sends the whole queue,
// the process holds every message it has not yet acked, and a backlog it
// never asked for becomes its memory problem (blocker B2).
func (b *Bus) setPrefetch(ch consumerChannel, s *subscription) error {
	if err := ch.Qos(b.prefetchFor(s.Subscription)); err != nil {
		return fmt.Errorf("rabbitmq: set prefetch: %w", err)
	}
	return nil
}

func startConsuming(ch consumerChannel, queue string) (<-chan amqp.Delivery, error) {
	deliveries, err := ch.Consume(queue)
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: consume: %w", err)
	}
	return deliveries, nil
}

// consume runs the delivery loop, rebuilding the subscription when the broker
// drops it and this bus owns its connection. A bus built by New does not, so
// there it reports the death and stops — the old behaviour, kept because a
// connection the caller owns cannot be replaced from here.
func (b *Bus) consume(cctx context.Context, s *subscription, ch consumerChannel, deliveries <-chan amqp.Delivery) {
	backoff := b.opts.ReconnectBackoff
	for {
		// The broker's reason for closing this channel. Read only after
		// deliveries closes, by which point amqp091-go has already delivered
		// the error (or closed the channel, giving nil for a clean shutdown).
		closeErr := ch.NotifyClose()
		dropped := b.session(cctx, s, ch, deliveries)
		ch.Close()

		switch afterSession(dropped, cctx.Err(), b.dial != nil) {
		case stopQuietly:
			return
		case reportAndStop:
			b.reportSubscriptionClosed(cctx, s.queue, closeErr)
			return
		}

		next, nextDeliveries, ok := b.reopenSubscription(cctx, s, &backoff)
		if !ok {
			return
		}
		ch, deliveries = next, nextDeliveries
	}
}

// sessionOutcome is what to do once a consume session has ended.
type sessionOutcome int

const (
	// stopQuietly: the caller asked for this. Cancel closes the delivery
	// channel too, so a shutdown can surface as a drop — and treating that as
	// an outage would both alert falsely and open a channel after the caller
	// believed the subscription was gone.
	stopQuietly sessionOutcome = iota
	// reportAndStop: the broker dropped us and this bus cannot redial, because
	// its connection belongs to whoever passed it to New.
	reportAndStop
	// rebuild: the broker dropped us and this bus owns its connection.
	rebuild
)

// afterSession decides what a finished session means. It is a function rather
// than three conditions inline because the cancellation arm is unreachable to
// test through the loop: Cancel and a channel drop can be ready at the same
// instant, and which one a select picks is not the caller's to arrange.
func afterSession(dropped bool, ctxErr error, canRedial bool) sessionOutcome {
	if !dropped || ctxErr != nil {
		return stopQuietly
	}
	if !canRedial {
		return reportAndStop
	}
	return rebuild
}

// reopenSubscription rebuilds until it succeeds or the context ends, on the
// bus's connection, redialed if it is gone. It never gives up on its own: a
// broker that is down is expected back, and a consumer that stopped trying is
// the outage this blocker was about.
func (b *Bus) reopenSubscription(cctx context.Context, s *subscription, backoff *events.ReadBackoff) (consumerChannel, <-chan amqp.Delivery, bool) {
	for {
		attempt, delay, escalate := backoff.Next()
		if !backoff.Wait(cctx, delay) {
			return nil, nil, false
		}
		conn, err := b.reconnect()
		if errors.Is(err, ErrBusClosed) {
			return nil, nil, false
		}
		if err != nil {
			s.logReconnectFailure(attempt, escalate, err)
			continue
		}
		ch, deliveries, err := b.openSubscription(conn, s)
		if err != nil {
			s.logReconnectFailure(attempt, escalate, err)
			continue
		}
		slog.Default().Info("rabbitmq: subscription resumed",
			slog.String("queue", s.queue),
			slog.Int("attempt", attempt))
		backoff.Reset()
		return ch, deliveries, true
	}
}

func (s *subscription) logReconnectFailure(attempt int, escalate bool, err error) {
	logReconnectFailure("rabbitmq: subscription still down after repeated reconnects",
		slog.String("queue", s.queue),
		"events routed to this queue are not being consumed", attempt, escalate, err)
}

// logReconnectFailure reports a failed rebuild of what subject names. It
// escalates once, when the backoff first reaches its ceiling — the point at
// which a run of failures stopped looking like a blip — and stays at WARN
// after, so a long outage does not bury the logs in ERRORs. Same shape as the
// kafka and redis read loops.
func logReconnectFailure(stillDown string, subject slog.Attr, impact string, attempt int, escalate bool, err error) {
	attrs := []any{
		subject,
		slog.Int("attempt", attempt),
		slog.String("error", err.Error()),
	}
	if escalate {
		slog.Default().Error(stillDown, append(attrs, slog.String("impact", impact))...)
		return
	}
	slog.Default().Warn("rabbitmq: reconnect failed, retrying", attrs...)
}

// session consumes until the delivery channel closes or the context ends. It
// reports true when the channel closed under it — the drop a reconnect answers.
func (b *Bus) session(cctx context.Context, s *subscription, ch consumerChannel, deliveries <-chan amqp.Delivery) (dropped bool) {
	sem := make(chan struct{}, s.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		select {
		case <-cctx.Done():
			return false
		case msg, ok := <-deliveries:
			if !ok {
				// Any connection or channel drop lands here. Returning quietly,
				// as this used to, made a total consumer outage
				// indistinguishable from a healthy idle service (audit EV-5).
				return true
			}
			var e events.Event
			if err := json.Unmarshal(msg.Body, &e); err != nil {
				s.drops.undecodable.report("events: rabbitmq message could not be decoded, discarding it",
					slog.String("queue", s.queue),
					slog.String("group", s.Group),
					slog.String("routing_key", msg.RoutingKey),
					slog.String("message_id", msg.MessageId),
					slog.String("error", err.Error()))
				msg.Nack(false, false)
				continue
			}
			if !matchesAny(s.Patterns, e.Type) {
				// A binding left by an earlier deploy's patterns, or another
				// service consuming this queue: either way not this handler's.
				s.drops.foreign.report("events: rabbitmq message does not match the subscription's patterns, discarding it",
					slog.String("queue", s.queue),
					slog.String("group", s.Group),
					slog.String("routing_key", msg.RoutingKey),
					slog.String("message_id", msg.MessageId),
					slog.String("type", e.Type))
				msg.Ack(false)
				continue
			}
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() {
					<-sem
					wg.Done()
				}()
				if shouldAck(events.DeliverWithRetry(cctx, b, s.Subscription, e), cctx.Err()) {
					msg.Ack(false)
				}
			}()
		}
	}
}

// reportSubscriptionClosed announces that a subscription has stopped consuming.
//
// A cancelled context means the caller asked for this, so it is not reported:
// Cancel closes the delivery channel too, and treating an orderly shutdown as an
// outage would train operators to ignore the alert that matters.
func (b *Bus) reportSubscriptionClosed(ctx context.Context, queue string, closeErr <-chan *amqp.Error) {
	if ctx.Err() != nil {
		return
	}

	var err error
	select {
	case amqpErr := <-closeErr:
		if amqpErr != nil {
			err = amqpErr
		}
	default:
	}
	if err == nil {
		// The delivery channel closed without the broker giving a reason —
		// a basic.cancel (the queue was deleted) reaches us this way.
		err = fmt.Errorf("delivery channel closed without an error; the queue may have been deleted")
	}

	slog.Default().Error("rabbitmq: subscription stopped and will not reconnect",
		slog.String("queue", queue),
		slog.String("error", err.Error()),
		slog.String("impact", "events routed to this queue are no longer consumed"))

	if b.opts.OnSubscriptionClosed != nil {
		b.opts.OnSubscriptionClosed(queue, err)
	}
}

// Close closes the underlying AMQP connection — the one the bus is currently
// holding, which for a NewWithDialer bus may not be the one it started with.
//
// Every subscription is stopped first, so none reads the closing connection as
// a drop: there is no reconnect, no ERROR and no OnSubscriptionClosed. It does
// not wait for their handlers, whose acknowledgements are then lost and their
// messages requeued by the broker. Publish and Subscribe return ErrBusClosed
// after it, and a second Close returns nil.
func (b *Bus) Close() error {
	b.runningMu.Lock()
	if b.closed.Swap(true) {
		b.runningMu.Unlock()
		return nil
	}
	stops := make([]context.CancelFunc, 0, len(b.running)+1)
	for _, stop := range b.running {
		stops = append(stops, stop)
	}
	if b.redialStop != nil {
		stops = append(stops, b.redialStop)
	}
	b.runningMu.Unlock()
	for _, stop := range stops {
		stop()
	}

	b.mu.Lock()
	if b.pubCh != nil {
		b.pubCh.Close()
		b.pubCh = nil
	}
	b.mu.Unlock()

	conn := b.currentConn()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func (b *Bus) openChannel() (*amqp.Channel, error) {
	return channelOn(b.currentConn())
}

// channelOn opens a channel on conn.
func channelOn(conn connection) (*amqp.Channel, error) {
	if conn == nil {
		return nil, fmt.Errorf("rabbitmq: no connection")
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: open channel: %w", err)
	}
	return ch, nil
}

// openPublishChannel opens a channel in confirm mode. Confirm mode is per
// channel and cannot be turned on later, so every replacement publish channel
// must go through here — a plain openChannel would silently downgrade Publish
// to fire-and-forget after the first reconnect.
func (b *Bus) openPublishChannel() (*amqp.Channel, error) {
	ch, err := b.openChannel()
	if err != nil {
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		ch.Close()
		return nil, fmt.Errorf("rabbitmq: enable publisher confirms: %w", err)
	}
	return ch, nil
}

func declareExchange(ch *amqp.Channel, name string) error {
	return ch.ExchangeDeclare(name, "topic", true, false, false, false, nil)
}

// prefetchFor returns the unacknowledged-message bound for one subscription:
// Options.Prefetch when set, otherwise the subscription's Concurrency, so a
// worker holds at most one message and the bound rises with the workers that
// have to drain it.
func (b *Bus) prefetchFor(sub events.Subscription) int {
	if b.opts.Prefetch > 0 {
		return b.opts.Prefetch
	}
	return sub.Concurrency
}

// shouldAck decides whether a delivered message is acknowledged.
//
// As Kafka: an unsettled delivery on a consumer that keeps running is acked
// anyway, and the event whose dead-lettering also failed is lost. Redis and
// NATS withhold here and let the broker redeliver.
//
// The reason used to be that prefetch was unlimited, so withheld messages
// accumulated without bound. Prefetch is now bounded (blocker B2), and the
// answer did not change — it got worse. Withheld messages are redelivered only
// when the channel closes, so with prefetch N a run of N unsettled deliveries
// fills the window and the consumer receives nothing further, for the life of
// the process. A handful of poison events would end consumption entirely, which
// is a heavier failure than losing the events themselves. Per-message
// acknowledgement is what lets redis and nats withhold one message without
// blocking the next; AMQP's prefetch window does not.
//
// This is a published delivery guarantee — see the adapter matrix in
// docs/src/advanced-topics/events-jobs.md — so a change here is a behaviour
// change rather than an implementation detail.
func shouldAck(settled bool, ctxErr error) bool {
	return settled || ctxErr == nil
}

// patternToBindingKey converts a glob pattern to an AMQP topic binding key.
// "*" → "#" (all), "invoice.*" → "invoice.*", "invoice.created" → "invoice.created".
func patternToBindingKey(pattern string) string {
	if pattern == "*" {
		return "#"
	}
	return pattern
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

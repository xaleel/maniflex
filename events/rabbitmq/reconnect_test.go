package rabbitmq

// Blocker B2, item 1. New is handed a connection it does not own and cannot
// redial, so a connection or channel drop ended every subscription on it for
// the life of the process: the app kept serving, and the queue silently stopped
// being consumed. NewWithDialer gives the bus a connection of its own, which is
// what makes rebuilding one possible.
//
//	go test ./events/rabbitmq/ -run TestReconnect

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/xaleel/maniflex/events"
)

// errBrokerDown stands in for a redial that cannot reach the broker.
var errBrokerDown = errors.New("broker is down")

// fakeBroker hands out a fresh channel per open, so a reconnect is observable
// as a second channel rather than inferred from a log line, and a fresh
// connection per dial, whose channels close with it.
type fakeBroker struct {
	mu       sync.Mutex
	channels []*fakeChannel
	openErrs []error
	conns    []*fakeConn
	dialed   int
	// dialHook, if set, runs at the start of every dial, outside mu.
	dialHook func()
	// dialClosed makes the next n dials return a connection that is already
	// closed, as one the broker drops straight after the handshake.
	dialClosed int
	// dialErrs fail the next dials in turn, while it has entries.
	dialErrs []error
	// failBind is given to every channel opened, as the binding key whose
	// bind fails.
	failBind string
}

func (b *fakeBroker) open(conn connection) (consumerChannel, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.openErrs) > 0 {
		err := b.openErrs[0]
		b.openErrs = b.openErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	fc, _ := conn.(*fakeConn)
	if fc != nil && fc.IsClosed() {
		return nil, errConnClosed
	}
	ch := newFakeChannel()
	ch.failBind = b.failBind
	b.channels = append(b.channels, ch)
	if fc != nil {
		fc.add(ch)
	}
	return ch, nil
}

// connect returns a new connection, counted as a dial only when dialing.
func (b *fakeBroker) connect() *fakeConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := &fakeConn{}
	b.conns = append(b.conns, c)
	return c
}

func (b *fakeBroker) dial() (connection, error) {
	if b.dialHook != nil {
		b.dialHook()
	}
	b.mu.Lock()
	b.dialed++
	if len(b.dialErrs) > 0 {
		err := b.dialErrs[0]
		b.dialErrs = b.dialErrs[1:]
		b.mu.Unlock()
		return nil, err
	}
	b.mu.Unlock()
	c := b.connect()
	b.mu.Lock()
	closed := b.dialClosed > 0
	if closed {
		b.dialClosed--
	}
	b.mu.Unlock()
	if closed {
		c.Close()
	}
	return c, nil
}

func (b *fakeBroker) dials() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dialed
}

func (b *fakeBroker) connCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.conns)
}

// latest is the connection dialed last, or the first one.
func (b *fakeBroker) latest() *fakeConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conns[len(b.conns)-1]
}

// errConnClosed is what opening a channel on a closed connection returns.
var errConnClosed = errors.New("fake: connection is closed")

// fakeConn is a connection whose channels close with it, as a real one's do:
// closing the connection ends every subscription consuming on it.
type fakeConn struct {
	mu       sync.Mutex
	closed   bool
	channels []*fakeChannel
}

func (c *fakeConn) owns(ch *fakeChannel) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.channels {
		if x == ch {
			return true
		}
	}
	return false
}

func (c *fakeConn) add(ch *fakeChannel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.channels = append(c.channels, ch)
}

// Channel serves the publish channel, which a fake cannot provide: the bus
// logs that it could not reopen it and carries on.
func (c *fakeConn) Channel() (*amqp.Channel, error) {
	return nil, errors.New("fake: no AMQP channels")
}

func (c *fakeConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Close reports amqp.ErrClosed for a connection already closed, as amqp091-go
// does.
func (c *fakeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return amqp.ErrClosed
	}
	c.closed = true
	chans := append([]*fakeChannel(nil), c.channels...)
	c.mu.Unlock()
	for _, ch := range chans {
		ch.drop()
	}
	return nil
}

func (b *fakeBroker) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.channels)
}

func (b *fakeBroker) at(i int) *fakeChannel {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.channels[i]
}

// busOnBroker returns a Bus that consumes from br, on a first connection that
// was not dialed. A dial marks the bus as owning its connection, which is what
// licenses it to rebuild a subscription.
func busOnBroker(br *fakeBroker, reconnects bool, opts ...Options) *Bus {
	b := &Bus{newConsumer: br.open, conn: br.connect()}
	if len(opts) > 0 {
		b.opts = opts[0]
	}
	if b.opts.ReconnectBackoff.Min == 0 {
		b.opts.ReconnectBackoff.Min = time.Millisecond
	}
	if b.opts.ReconnectBackoff.Max == 0 {
		b.opts.ReconnectBackoff.Max = 2 * time.Millisecond
	}
	if reconnects {
		b.dial = br.dial
	}
	return b
}

func TestReconnect_ResumesConsumingAfterTheChannelDrops(t *testing.T) {
	br := &fakeBroker{}
	handled := make(chan uint64, 4)

	cancel, err := busOnBroker(br, true).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"widget.*"},
		Handler: func(_ context.Context, e events.Event) error {
			handled <- 1
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	first, ack := br.at(0), &fakeAcknowledger{}
	first.deliver(t, ack, 1, events.Event{ID: "e1", Type: "widget.created"})
	<-handled

	// The broker drops the channel out from under the consumer.
	first.drop()

	waitFor(t, "a replacement channel to be opened", func() bool { return br.count() == 2 })

	second := br.at(1)
	second.deliver(t, ack, 2, events.Event{ID: "e2", Type: "widget.created"})
	select {
	case <-handled:
	case <-time.After(3 * time.Second):
		t.Fatal("the resumed subscription did not deliver")
	}
}

// The rebuilt subscription must re-declare everything: a fresh channel knows
// nothing about the exchange, the queue, its bindings, or the prefetch bound.
func TestReconnect_RestoresTopologyAndPrefetch(t *testing.T) {
	br := &fakeBroker{}

	cancel, err := busOnBroker(br, true).Subscribe(context.Background(), events.Subscription{
		Group:       "billing",
		Patterns:    []string{"invoice.*", "receipt.issued"},
		Concurrency: 3,
		Handler:     func(context.Context, events.Event) error { return nil },
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	br.at(0).drop()
	waitFor(t, "a replacement channel to be opened", func() bool { return br.count() == 2 })

	second := br.at(1)
	waitFor(t, "the queue to be redeclared", func() bool {
		second.mu.Lock()
		defer second.mu.Unlock()
		return len(second.queues) == 1 && len(second.binds) == 2
	})
	if got := second.qosPrefetch(); got != 3 {
		t.Errorf("prefetch on the rebuilt channel = %d, want 3", got)
	}
	second.mu.Lock()
	queue, binds := second.queues[0], append([]string(nil), second.binds...)
	second.mu.Unlock()
	if queue != "maniflex.billing" {
		t.Errorf("queue = %q, want maniflex.billing", queue)
	}
	if binds[0] != "invoice.*" || binds[1] != "receipt.issued" {
		t.Errorf("bindings = %v, want [invoice.* receipt.issued]", binds)
	}
}

// A bus given a connection it does not own keeps the old contract: report the
// death loudly and stop, because it has no way to dial a replacement.
func TestReconnect_WithoutADialerReportsAndStops(t *testing.T) {
	br := &fakeBroker{}
	reported := make(chan string, 1)

	cancel, err := busOnBroker(br, false, Options{
		OnSubscriptionClosed: func(queue string, _ error) { reported <- queue },
	}).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"*"},
		Handler:  func(context.Context, events.Event) error { return nil },
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	br.at(0).drop()

	select {
	case queue := <-reported:
		if queue != "maniflex.default" {
			t.Errorf("reported queue %q, want maniflex.default", queue)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a dropped subscription was not reported")
	}
	if got := br.count(); got != 1 {
		t.Errorf("opened %d channels, want 1: a bus with no dialer must not rebuild", got)
	}
}

// Cancel while the consumer is between reconnect attempts must return, not
// wait out the backoff or spin for ever.
func TestReconnect_CancelDuringBackoffReturns(t *testing.T) {
	br := &fakeBroker{openErrs: []error{nil, errBrokerDown, errBrokerDown, errBrokerDown}}

	cancel, err := busOnBroker(br, true, Options{
		ReconnectBackoff: events.ReadBackoff{Min: time.Second, Max: time.Second},
	}).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"*"},
		Handler:  func(context.Context, events.Event) error { return nil },
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	br.at(0).drop()
	waitFor(t, "the first reconnect attempt to fail", func() bool { return br.count() == 1 })

	returned := make(chan struct{})
	go func() { cancel(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("Cancel did not return while the consumer was in reconnect backoff")
	}
}

// An orderly Cancel is not a drop: it must not trigger a reconnect.
func TestReconnect_CancelDoesNotRebuild(t *testing.T) {
	br := &fakeBroker{}

	cancel, err := busOnBroker(br, true).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"*"},
		Handler:  func(context.Context, events.Event) error { return nil },
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	cancel()
	time.Sleep(20 * time.Millisecond)

	if got := br.count(); got != 1 {
		t.Errorf("opened %d channels after Cancel, want 1", got)
	}
}

// ── EVT-8: one drop, one dial ───────────────────────────────────────────────

// subscribeGroups starts one subscription per group on b and returns a cancel
// for all of them.
func subscribeGroups(t *testing.T, b *Bus, groups ...string) {
	t.Helper()
	for _, g := range groups {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Group:    g,
			Patterns: []string{"*"},
			Handler:  func(context.Context, events.Event) error { return nil },
		})
		if err != nil {
			t.Fatalf("Subscribe %s: %v", g, err)
		}
		t.Cleanup(cancel)
	}
}

// A drop that ends two subscriptions is redialed once, and both rebuild on
// that one connection. Each used to dial its own and close the connection the
// other had just rebuilt on, so they redialed each other for ever.
func TestReconnect_OneDropIsRedialedOnce(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true, Options{
		// Spread out, so the second notices after the first has redialed.
		ReconnectBackoff: events.ReadBackoff{Min: 20 * time.Millisecond, Max: 40 * time.Millisecond},
	})
	subscribeGroups(t, b, "a", "b")

	br.latest().Close()
	waitFor(t, "both subscriptions to rebuild", func() bool { return br.count() == 4 })
	time.Sleep(150 * time.Millisecond)

	if n := br.dials(); n != 1 {
		t.Errorf("one drop was redialed %d times, want 1", n)
	}
	if n := br.count(); n != 4 {
		t.Errorf("%d channels opened, want 4: the subscriptions are still rebuilding", n)
	}
	conn := br.latest()
	if !conn.owns(br.at(2)) || !conn.owns(br.at(3)) {
		t.Error("the subscriptions did not both rebuild on the connection that was dialed")
	}
}

// Subscriptions that notice a drop at the same moment still dial once: the
// second waits for the first's dial and uses its connection.
func TestReconnect_SimultaneousNoticesDialOnce(t *testing.T) {
	br := &fakeBroker{dialHook: func() { time.Sleep(30 * time.Millisecond) }}
	b := busOnBroker(br, true)
	subscribeGroups(t, b, "a", "b", "c")

	br.latest().Close()
	waitFor(t, "every subscription to rebuild", func() bool { return br.count() == 6 })

	if n := br.dials(); n != 1 {
		t.Errorf("one drop noticed by three subscriptions was redialed %d times, want 1", n)
	}
}

// A channel that closed while its connection stayed up (a deleted queue, a
// channel error) reopens on that connection. Redialing would end every other
// subscription's channel too.
func TestReconnect_ChannelDropKeepsTheConnection(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	subscribeGroups(t, b, "a", "b")
	first, other := br.at(0), br.at(1)

	first.drop()
	waitFor(t, "the dropped subscription to rebuild", func() bool { return br.count() == 3 })

	if n := br.dials(); n != 0 {
		t.Errorf("a channel drop on a live connection dialed %d times, want 0", n)
	}
	if !br.latest().owns(br.at(2)) {
		t.Error("the subscription did not rebuild on the connection it was on")
	}
	ack := &fakeAcknowledger{}
	other.deliver(t, ack, 1, events.Event{ID: "e1", Type: "widget.created"})
	waitFor(t, "the other subscription to keep consuming", func() bool { return len(ack.ackedTags()) == 1 })
}

// A connection that dies before a subscription can open on it is replaced in
// turn, rather than tried again for ever.
func TestReconnect_DeadReplacementIsRedialed(t *testing.T) {
	br := &fakeBroker{dialClosed: 1}
	b := busOnBroker(br, true)
	subscribeGroups(t, b, "a")

	br.latest().Close()
	waitFor(t, "the subscription to rebuild", func() bool { return br.count() == 2 })

	if n := br.dials(); n != 2 {
		t.Errorf("dialed %d times, want 2: once for the drop, once for the dead replacement", n)
	}
}

// The loop cannot test its own cancellation arm: Cancel closes the delivery
// channel, so a shutdown and a drop can both be ready at the same instant and
// which one the select picks is not the test's to arrange. The decision is a
// function for exactly that reason, and this covers every combination of it.
func TestAfterSession(t *testing.T) {
	cases := []struct {
		name      string
		dropped   bool
		ctxErr    error
		canRedial bool
		want      sessionOutcome
		why       string
	}{
		{
			name: "cancelled, no drop", dropped: false, ctxErr: context.Canceled,
			canRedial: true, want: stopQuietly,
			why: "the caller asked for this",
		},
		{
			name: "dropped while shutting down", dropped: true, ctxErr: context.Canceled,
			canRedial: true, want: stopQuietly,
			why: "Cancel closes the delivery channel too, so a shutdown surfaces " +
				"as a drop — rebuilding here opens a channel after the caller " +
				"believed the subscription was gone",
		},
		{
			name: "dropped, bus owns its connection", dropped: true, ctxErr: nil,
			canRedial: true, want: rebuild,
			why: "the outage this blocker exists to end",
		},
		{
			name: "dropped, connection belongs to the caller", dropped: true, ctxErr: nil,
			canRedial: false, want: reportAndStop,
			why: "a bus built by New cannot dial a replacement, so the death is " +
				"made loud instead",
		},
		{
			name: "no drop, no cancellation", dropped: false, ctxErr: nil,
			canRedial: true, want: stopQuietly,
			why: "the session ended for neither reason; do nothing rather than loop",
		},
		{
			name: "cancelled and cannot redial", dropped: true, ctxErr: context.Canceled,
			canRedial: false, want: stopQuietly,
			why: "an orderly shutdown is not an outage, whoever owns the connection",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := afterSession(tc.dropped, tc.ctxErr, tc.canRedial)
			if got != tc.want {
				t.Errorf("afterSession(dropped=%v, ctxErr=%v, canRedial=%v) = %d, want %d — %s",
					tc.dropped, tc.ctxErr, tc.canRedial, got, tc.want, tc.why)
			}
		})
	}
}

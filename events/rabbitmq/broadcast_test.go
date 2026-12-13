package rabbitmq

// A Broadcast subscription consumes a queue of its own: server-named,
// exclusive to its connection and deleted with its channel. So every one of
// them, on every replica, receives every event, and none leaves a queue on the
// broker. realtime.Hub needs that, because its replicas each serve their own
// clients.
//
//	go test ./events/rabbitmq/ -run TestBroadcast

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

func broadcastOn(t *testing.T, b *Bus, h events.Handler, patterns ...string) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns:  patterns,
		Broadcast: true,
		Group:     "ignored",
		Handler:   h,
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	return cancel
}

func noop(context.Context, events.Event) error { return nil }

// declared returns what ch was asked to declare and bind.
func declared(ch *fakeChannel) (durable, temporary, bound, binds []string) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return slices.Clone(ch.queues), slices.Clone(ch.temporary), slices.Clone(ch.bound), slices.Clone(ch.binds)
}

func TestBroadcast_DeclaresATemporaryQueue(t *testing.T) {
	br := &fakeBroker{}
	broadcastOn(t, busOnBroker(br, true), noop, "widget.*", "order.placed")

	durable, temporary, bound, binds := declared(br.at(0))
	if len(durable) > 0 {
		t.Errorf("a broadcast subscription declared durable queues %v", durable)
	}
	if len(temporary) != 1 {
		t.Fatalf("declared %d temporary queues, want 1", len(temporary))
	}
	if want := []string{temporary[0], temporary[0]}; !slices.Equal(bound, want) {
		t.Errorf("bound queues %v, want both bindings on %q", bound, temporary[0])
	}
	if want := []string{"widget.*", "order.placed"}; !slices.Equal(binds, want) {
		t.Errorf("binding keys %v, want %v", binds, want)
	}
}

func TestBroadcast_Delivers(t *testing.T) {
	br := &fakeBroker{}
	handled := make(chan string, 1)
	broadcastOn(t, busOnBroker(br, true), func(_ context.Context, e events.Event) error {
		handled <- e.ID
		return nil
	}, "widget.*")

	ack := &fakeAcknowledger{}
	br.at(0).deliver(t, ack, 1, events.Event{ID: "e1", Type: "widget.made"})
	select {
	case id := <-handled:
		if id != "e1" {
			t.Errorf("handled %q, want e1", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the broadcast subscription did not deliver")
	}
}

// Its queue went with the channel, so a rebuilt subscription declares and
// binds a new one.
func TestBroadcast_ReconnectDeclaresANewQueue(t *testing.T) {
	br := &fakeBroker{}
	handled := make(chan string, 2)
	broadcastOn(t, busOnBroker(br, true), func(_ context.Context, e events.Event) error {
		handled <- e.ID
		return nil
	}, "widget.*")

	first := br.at(0)
	first.drop()
	waitFor(t, "a replacement channel to be opened", func() bool { return br.count() == 2 })
	second := br.at(1)
	waitFor(t, "the replacement to be bound", func() bool { _, _, bound, _ := declared(second); return len(bound) == 1 })

	_, old, _, _ := declared(first)
	_, fresh, bound, _ := declared(second)
	if len(fresh) != 1 || fresh[0] == old[0] {
		t.Fatalf("the rebuilt subscription declared %v, want one new queue (the old was %v)", fresh, old)
	}
	if bound[0] != fresh[0] {
		t.Errorf("bound %q, want the new queue %q", bound[0], fresh[0])
	}

	second.deliver(t, &fakeAcknowledger{}, 1, events.Event{ID: "e2", Type: "widget.made"})
	select {
	case <-handled:
	case <-time.After(3 * time.Second):
		t.Fatal("the rebuilt subscription did not deliver")
	}
}

// Nothing is reserved, so any number of broadcast subscriptions run beside
// each other and beside the group subscription.
func TestBroadcast_IsNeverRefused(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	broadcastOn(t, b, noop, "widget.*")
	broadcastOn(t, b, noop, "widget.*")
	cancel, err := subscribeOn(b, context.Background(), "", "widget.*")
	if err != nil {
		t.Fatalf("a group subscription beside broadcast ones was refused: %v", err)
	}
	t.Cleanup(cancel)
}

// MUST STILL WORK: with broadcast subscriptions running, a second one in a
// group is still refused.
func TestBroadcast_GroupRefusalStillHolds(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	broadcastOn(t, b, noop, "widget.*")
	cancel, err := subscribeOn(b, context.Background(), "billing", "widget.*")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	broadcastOn(t, b, noop, "widget.*")
	if _, err := subscribeOn(b, context.Background(), "billing", "order.*"); err == nil {
		t.Error("a second subscription in the same group was accepted")
	}
}

// Close stops a broadcast subscription first, like any other, so a New bus
// does not report it as an outage.
func TestBroadcast_CloseIsQuiet(t *testing.T) {
	logs := recordLogs(t)
	reported := make(chan string, 1)
	b := busOnBroker(&fakeBroker{}, false, Options{
		OnSubscriptionClosed: func(queue string, _ error) { reported <- queue },
	})
	broadcastOn(t, b, noop, "widget.*")

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case q := <-reported:
		t.Errorf("Close was reported to OnSubscriptionClosed as an outage on %s", q)
	case <-time.After(50 * time.Millisecond):
	}
	if e := logs.errors(); len(e) != 0 {
		t.Errorf("Close logged at ERROR: %+v", e)
	}
}

func callOrder(ch *fakeChannel) []string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return slices.Clone(ch.calls)
}

// The queue is consumed before it is bound. RabbitMQ deletes an auto-delete
// queue when its last consumer goes, but never one that has had none, so a
// queue bound first and then failing stayed on the broker until the
// connection closed.
func TestBroadcast_ConsumesBeforeBinding(t *testing.T) {
	br := &fakeBroker{}
	broadcastOn(t, busOnBroker(br, true), noop, "widget.*", "order.placed")
	want := []string{"qos", "temporary", "consume", "bind widget.*", "bind order.placed"}
	if got := callOrder(br.at(0)); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

// A failed bind is the caller's error, and the channel is closed, taking the
// consumer and so the queue with it.
func TestBroadcast_FailedBindClosesTheChannel(t *testing.T) {
	br := &fakeBroker{failBind: "order.placed"}
	cancel, err := busOnBroker(br, false).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"widget.*", "order.placed"}, Broadcast: true, Handler: noop,
	})
	if err == nil {
		cancel()
		t.Fatal("Subscribe succeeded although a bind failed")
	}
	ch := br.at(0)
	if want := []string{"qos", "temporary", "consume", "bind widget.*", "bind order.placed"}; !slices.Equal(callOrder(ch), want) {
		t.Errorf("calls %v, want %v", callOrder(ch), want)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if !ch.closed {
		t.Error("the channel of the failed subscription was left open")
	}
}

// MUST STILL WORK: a group's durable queue is bound before it is consumed, as
// before. It is meant to outlive a failure, and a consumer on it before its
// bindings are in place would gain nothing.
func TestBroadcast_GroupOrderIsUnchanged(t *testing.T) {
	br := &fakeBroker{}
	cancel, err := busOnBroker(br, true).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"widget.*", "order.placed"}, Group: "g", Handler: noop,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	want := []string{"declare", "bind widget.*", "bind order.placed", "qos", "consume"}
	if got := callOrder(br.at(0)); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

package rabbitmq

// EVT-13: a message that would not decode was rejected, and one of a type the
// subscription does not match was acked, both without a word. A producer that
// changed the envelope, a binding left by an earlier deploy, or another service
// on the queue made a consumer that looked healthy while discarding
// everything. Both now log at WARN, at most once a minute per reason per
// subscription.
//
//	go test ./events/rabbitmq/ -run TestDiscard

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/xaleel/maniflex/events"
)

// discarder subscribes group "billing" to invoice.* on a fake channel and
// returns it with the channel of delivered events.
func discarder(t *testing.T) (*fakeChannel, <-chan events.Event) {
	t.Helper()
	ch := newFakeChannel()
	got := make(chan events.Event, 16)
	cancel, err := busOn(ch).Subscribe(context.Background(), events.Subscription{
		Group: "billing", Patterns: []string{"invoice.*"},
		Handler: func(_ context.Context, e events.Event) error {
			got <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	return ch, got
}

func message(ack amqp.Acknowledger, tag uint64, routingKey, id string, body []byte) amqp.Delivery {
	return amqp.Delivery{Acknowledger: ack, DeliveryTag: tag, RoutingKey: routingKey, MessageId: id, Body: body}
}

func eventBody(t *testing.T, typ, id string) []byte {
	t.Helper()
	b, err := json.Marshal(events.Event{ID: id, Type: typ})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDiscard_UndecodableMessageIsLoggedAndRejected(t *testing.T) {
	logs := recordLogs(t)
	ch, got := discarder(t)
	ack := &fakeAcknowledger{}

	ch.deliveries <- message(ack, 1, "invoice.created", "m-1", []byte("{not json"))

	waitFor(t, "the message to be rejected", func() bool { return len(ack.nackedTags()) == 1 })
	if ack.nackedTags()[0].requeue {
		t.Error("rejected with requeue: it would be redelivered for ever")
	}
	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for an undecodable message, want 1: %+v", len(w), w)
	}
	for k, want := range map[string]any{
		"queue": "maniflex.billing", "group": "billing",
		"routing_key": "invoice.created", "message_id": "m-1",
	} {
		if w[0].attrs[k] != want {
			t.Errorf("%s = %#v, want %#v", k, w[0].attrs[k], want)
		}
	}
	if w[0].attrs["error"] == nil {
		t.Error("the WARN does not say why the message would not decode")
	}
	select {
	case e := <-got:
		t.Errorf("an undecodable message reached the handler: %+v", e)
	default:
	}
}

func TestDiscard_ForeignTypeIsLoggedAndAcked(t *testing.T) {
	logs := recordLogs(t)
	ch, got := discarder(t)
	ack := &fakeAcknowledger{}

	ch.deliveries <- message(ack, 1, "order.created", "m-2", eventBody(t, "order.created", "e-2"))

	waitFor(t, "the message to be acked", func() bool { return len(ack.ackedTags()) == 1 })
	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for a foreign message, want 1: %+v", len(w), w)
	}
	for k, want := range map[string]any{
		"queue": "maniflex.billing", "group": "billing",
		"routing_key": "order.created", "message_id": "m-2", "type": "order.created",
	} {
		if w[0].attrs[k] != want {
			t.Errorf("%s = %#v, want %#v", k, w[0].attrs[k], want)
		}
	}
	select {
	case e := <-got:
		t.Errorf("a foreign message reached the handler: %+v", e)
	default:
	}
}

func TestDiscard_SubscriptionLogsOnceForARun(t *testing.T) {
	logs := recordLogs(t)
	ch, _ := discarder(t)
	ack := &fakeAcknowledger{}
	for i := range 5 {
		ch.deliveries <- message(ack, uint64(i+1), "invoice.created", "", []byte("{not json"))
	}
	waitFor(t, "every message to be rejected", func() bool { return len(ack.nackedTags()) == 5 })
	if n := len(logs.warns()); n != 1 {
		t.Errorf("%d WARNs for 5 undecodable messages within a minute, want 1", n)
	}
}

// The limit is kept per subscription, and survives a reconnect: a rebuilt
// channel does not start the minute again.
func TestDiscard_LimitOutlivesAReconnect(t *testing.T) {
	logs := recordLogs(t)
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	cancel, err := subscribeOn(b, context.Background(), "billing", "invoice.*")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()
	ack := &fakeAcknowledger{}

	br.at(0).deliveries <- message(ack, 1, "invoice.created", "", []byte("{not json"))
	waitFor(t, "the first message to be rejected", func() bool { return len(ack.nackedTags()) == 1 })
	br.at(0).drop()
	waitFor(t, "the subscription to rebuild", func() bool { return br.count() == 2 })
	br.at(1).deliveries <- message(ack, 1, "invoice.created", "", []byte("{not json"))
	waitFor(t, "the second message to be rejected", func() bool { return len(ack.nackedTags()) == 2 })

	if n := len(logs.warns()); n != 1 {
		t.Errorf("%d WARNs for 2 undecodable messages either side of a reconnect, want 1", n)
	}
}

func TestDiscard_SubscriptionsAreLimitedSeparately(t *testing.T) {
	logs := recordLogs(t)
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	for _, g := range []string{"billing", "audit"} {
		cancel, err := subscribeOn(b, context.Background(), g, "invoice.*")
		if err != nil {
			t.Fatalf("Subscribe %s: %v", g, err)
		}
		defer cancel()
	}
	ack := &fakeAcknowledger{}
	br.at(0).deliveries <- message(ack, 1, "invoice.created", "", []byte("{not json"))
	br.at(1).deliveries <- message(ack, 1, "invoice.created", "", []byte("{not json"))
	waitFor(t, "both messages to be rejected", func() bool { return len(ack.nackedTags()) == 2 })

	if n := len(logs.warns()); n != 2 {
		t.Errorf("%d WARNs for one undecodable message on each of two subscriptions, want 2", n)
	}
}

func TestDiscard_ReasonsAreLimitedSeparately(t *testing.T) {
	logs := recordLogs(t)
	ch, _ := discarder(t)
	ack := &fakeAcknowledger{}
	ch.deliveries <- message(ack, 1, "invoice.created", "", []byte("{not json"))
	ch.deliveries <- message(ack, 2, "order.created", "", eventBody(t, "order.created", "e"))
	waitFor(t, "both messages to be settled", func() bool {
		return len(ack.nackedTags()) == 1 && len(ack.ackedTags()) == 1
	})
	if n := len(logs.warns()); n != 2 {
		t.Errorf("%d WARNs for one undecodable and one foreign message, want 2", n)
	}
}

func TestDiscard_ReporterCountsWhatItSuppressed(t *testing.T) {
	logs := recordLogs(t)
	rep := dropReporter{interval: 50 * time.Millisecond}
	for range 5 {
		rep.report("dropped")
	}
	if n := len(logs.warns()); n != 1 {
		t.Fatalf("%d WARNs within the interval, want 1", n)
	}
	time.Sleep(60 * time.Millisecond)
	rep.report("dropped")
	w := logs.warns()
	if len(w) != 2 {
		t.Fatalf("%d WARNs after the interval, want 2", len(w))
	}
	if w[1].attrs["suppressed_since_last"] != int64(4) {
		t.Errorf("suppressed_since_last = %#v, want 4", w[1].attrs["suppressed_since_last"])
	}
}

// MUST STILL WORK: a matching message is delivered, acknowledged, and logs
// nothing.
func TestDiscard_MatchingMessageIsQuiet(t *testing.T) {
	logs := recordLogs(t)
	ch, got := discarder(t)
	ack := &fakeAcknowledger{}
	ch.deliveries <- message(ack, 1, "invoice.created", "m-3", eventBody(t, "invoice.created", "ok"))
	if e := <-got; e.ID != "ok" {
		t.Fatalf("handler got %q", e.ID)
	}
	waitFor(t, "the message to be acknowledged", func() bool { return len(ack.ackedTags()) == 1 })
	if w := logs.warns(); len(w) != 0 {
		t.Errorf("a delivered message logged %+v", w)
	}
}

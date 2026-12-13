package nats

// A Broadcast subscription has an ordered consumer per subject: ephemeral,
// starting at new messages and taking no acknowledgements, so every one of
// them, on every replica, receives every message, and none leaves a durable on
// the server. realtime.Hub needs that, because its replicas each serve their
// own clients.
//
//	go test ./events/nats/ -run TestBroadcast

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/xaleel/maniflex/events"
)

func TestBroadcast_UsesAnEphemeralConsumer(t *testing.T) {
	ops := &fakeOps{}
	subscribeWith(t, ops, events.Subscription{
		Patterns:  []string{"invoice.*", "order.placed"},
		Broadcast: true,
		Handler:   noopHandler,
	})

	got := ops.recorded()
	if len(got) != 2 {
		t.Fatalf("%d subscriptions, want one per subject: %+v", len(got), got)
	}
	for i, want := range []string{"invoice.>", "order.placed"} {
		if !got[i].ephemeral || got[i].subject != want {
			t.Errorf("subscription %d is %+v, want an ephemeral one on %q", i, got[i], want)
		}
	}
	if len(ops.ensured) > 0 {
		t.Errorf("a broadcast subscription created durables: %v", ops.ensured)
	}
}

func TestBroadcast_AcknowledgesNothing(t *testing.T) {
	ops := &fakeOps{}
	var handled atomic.Int32
	subscribeWith(t, ops, events.Subscription{
		Patterns:  []string{"invoice.created"},
		Broadcast: true,
		Handler: func(context.Context, events.Event) error {
			handled.Add(1)
			return nil
		},
	})
	dispatch := ops.onlyDispatch(t)

	ok := newFakeDelivery(t, "invoice.created", "e1")
	foreign := newFakeDelivery(t, "order.placed", "e2")
	bad := &fakeDelivery{body: []byte("{not json"), subj: "invoice.created"}
	for _, d := range []*fakeDelivery{ok, foreign, bad} {
		dispatch(d)
	}
	eventually(t, "the matching message to be handled", func() bool { return handled.Load() == 1 })

	for name, d := range map[string]*fakeDelivery{"handled": ok, "foreign": foreign, "undecodable": bad} {
		if n := d.acks.Load(); n != 0 {
			t.Errorf("the %s message was acknowledged %d time(s)", name, n)
		}
	}
}

// Nothing is held, so any number of broadcast subscriptions run beside each
// other and beside the group subscription on the same subject.
func TestBroadcast_IsNeverRefused(t *testing.T) {
	b := busWithOps(&fakeOps{})
	for i := range 2 {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{"*"}, Broadcast: true, Group: "same", Handler: noopHandler,
		})
		if err != nil {
			t.Fatalf("broadcast subscription %d: %v", i, err)
		}
		t.Cleanup(cancel)
	}
	cancel, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noopHandler})
	if err != nil {
		t.Fatalf("a group subscription beside broadcast ones was refused: %v", err)
	}
	t.Cleanup(cancel)
}

// MUST STILL WORK: a group subscription is still refused a second time, and
// still binds a durable.
func TestBroadcast_GroupSubscriptionsAreUnchanged(t *testing.T) {
	ops := &fakeOps{}
	b := busWithOps(ops)
	cancel, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noopHandler})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	if got := ops.recorded(); len(got) != 1 || got[0].ephemeral || got[0].durable == "" {
		t.Errorf("group subscription recorded as %+v, want a bound durable", got)
	}
	if _, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noopHandler}); err == nil {
		t.Error("a second subscription in the default group was accepted")
	}
}

func TestBroadcast_CancelUnsubscribes(t *testing.T) {
	ops := &fakeOps{}
	cancel := subscribeWith(t, ops, events.Subscription{
		Patterns: []string{"invoice.*"}, Broadcast: true, Handler: noopHandler,
	})
	cancel()
	for i, s := range ops.subs {
		if !s.isUnsubscribed() {
			t.Errorf("subscription %d is still subscribed after Cancel", i)
		}
	}
}

// A subject that fails to subscribe fails Subscribe, and the ones already
// subscribed are undone.
func TestBroadcast_FailedSubjectUndoesTheRest(t *testing.T) {
	ops := &fakeOps{failOn: "order.>"}
	_, err := busWithOps(ops).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.*", "order.*"}, Broadcast: true, Handler: noopHandler,
	})
	if err == nil {
		t.Fatal("Subscribe succeeded with a subject that could not be subscribed")
	}
	if len(ops.subs) != 1 || !ops.subs[0].isUnsubscribed() {
		t.Errorf("the subject subscribed before the failure was left subscribed")
	}
}

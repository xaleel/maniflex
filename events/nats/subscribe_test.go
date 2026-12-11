package nats

// Audit EVT-12: subscriptions with the same Group on the same subject bind the
// same durable as members of one queue group, so two handlers for one event
// type in one process each saw part of the events. Subscribe now refuses the
// second.
//
// Audit EVT-9, lifecycle half: Cancel returned while handlers were still
// running, and a subscription whose ctx ended stayed bound, taking messages it
// could only fail. Cancel now waits for them, and an ended ctx stops the
// subscription and frees its durables.
//
//	go test ./events/nats/ -run 'TestSubscribe|TestCancel'

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

func TestSubscribe_RefusesSecondSubscriptionOnSameDurable(t *testing.T) {
	ops := &fakeOps{}
	b := busWithOps(ops)
	if _, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created"}, Handler: noopHandler,
	}); err != nil {
		t.Fatal(err)
	}

	_, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"order.created", "invoice.created"}, Handler: noopHandler,
	})
	if err == nil {
		t.Fatal("a second subscription in the same group on the same subject was accepted; " +
			"the two split the durable's messages and each handler sees part of the events")
	}
	want := durableName("default", "invoice.created")
	for _, s := range []string{want, `"default"`, "Group"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not mention %s", err, s)
		}
	}
	if n := len(ops.recorded()); n != 1 {
		t.Errorf("refused, but %d consumers are now bound", n)
	}
}

// A refused subscription holds nothing, so the subject it did not share is
// still free for the next one.
func TestSubscribe_RefusalHoldsNothing(t *testing.T) {
	b := busWithOps(&fakeOps{})
	sub := func(patterns ...string) error {
		_, err := b.Subscribe(context.Background(), events.Subscription{Patterns: patterns, Handler: noopHandler})
		return err
	}
	if err := sub("invoice.created"); err != nil {
		t.Fatal(err)
	}
	_ = sub("order.created", "invoice.created")
	if err := sub("order.created"); err != nil {
		t.Errorf("the refused subscription left order.created held: %v", err)
	}
}

func TestSubscribe_DistinctGroupsShareASubject(t *testing.T) {
	bus := busWithOps(&fakeOps{})
	for _, g := range []string{"billing", "audit"} {
		if _, err := bus.Subscribe(context.Background(), events.Subscription{
			Group: g, Patterns: []string{"invoice.created"}, Handler: noopHandler,
		}); err != nil {
			t.Fatalf("group %q: %v", g, err)
		}
	}
}

func TestSubscribe_DifferentSubjectsShareAGroup(t *testing.T) {
	bus := busWithOps(&fakeOps{})
	for _, p := range []string{"invoice.created", "invoice.*", "order.created"} {
		if _, err := bus.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{p}, Handler: noopHandler,
		}); err != nil {
			t.Fatalf("pattern %q: %v", p, err)
		}
	}
}

// "invoice.*" becomes the filter "invoice.>", so the two patterns would bind
// one durable twice.
func TestSubscribe_EquivalentPatternsBindOnce(t *testing.T) {
	ops := &fakeOps{}
	subscribeWith(t, ops, events.Subscription{Patterns: []string{"invoice.*", "invoice.>"}, Handler: noopHandler})
	if got := ops.recorded(); len(got) != 1 {
		t.Errorf("bound %v: one filter subject, bound twice", got)
	}
}

func TestSubscribe_CancelReleasesTheDurables(t *testing.T) {
	b := busWithOps(&fakeOps{})
	for i := range 100 {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{"invoice.created", "order.*"}, Handler: noopHandler,
		})
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		cancel()
	}
}

// A failed bind undoes the subjects already bound and holds nothing.
func TestSubscribe_FailedBindUndoesTheRest(t *testing.T) {
	ops := &fakeOps{failOn: "order.created"}
	b := busWithOps(ops)
	_, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created", "order.created"}, Handler: noopHandler,
	})
	if err == nil || !strings.Contains(err.Error(), "order.created") {
		t.Fatalf("Subscribe error = %v, want one naming order.created", err)
	}
	ops.mu.Lock()
	for _, s := range ops.subs {
		if !s.isUnsubscribed() {
			t.Error("the subject bound before the failure was left bound")
		}
	}
	ops.failOn = ""
	ops.mu.Unlock()
	if _, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created"}, Handler: noopHandler,
	}); err != nil {
		t.Errorf("the failed subscription left its durables held: %v", err)
	}
}

// MUST STILL WORK: a consumer that cannot be ensured fails Subscribe, as a
// failed QueueSubscribe did.
func TestSubscribe_FailedEnsureIsReturned(t *testing.T) {
	ops := &fakeOps{ensureErr: errors.New("nats: no stream matches subject")}
	if _, err := busWithOps(ops).Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created"}, Handler: noopHandler,
	}); err == nil {
		t.Fatal("Subscribe succeeded with no consumer to bind")
	}
	if n := len(ops.recorded()); n != 0 {
		t.Errorf("%d subscriptions bound without a consumer", n)
	}
}

func TestSubscribe_EndedContextStopsTheSubscription(t *testing.T) {
	ops := &fakeOps{}
	b := busWithOps(ops)
	ctx, end := context.WithCancel(context.Background())
	if _, err := b.Subscribe(ctx, events.Subscription{Patterns: []string{"invoice.created"}, Handler: noopHandler}); err != nil {
		t.Fatal(err)
	}
	end()

	eventually(t, "the subscription to unbind after ctx ended", func() bool {
		ops.mu.Lock()
		defer ops.mu.Unlock()
		return ops.subs[0].isUnsubscribed()
	})
	eventually(t, "the durable to be released after ctx ended", func() bool {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{"invoice.created"}, Handler: noopHandler,
		})
		if err != nil {
			return false
		}
		cancel()
		return true
	})
}

// Cancel returns once the handlers it cancelled have, so a caller that
// cancels and then closes the connection does not cut off their acks.
func TestCancel_WaitsForInFlightHandlers(t *testing.T) {
	ops := &fakeOps{}
	started := make(chan struct{})
	var finished atomic.Bool
	cancel := subscribeWith(t, ops, events.Subscription{
		Patterns: []string{"invoice.created"},
		Handler: func(ctx context.Context, _ events.Event) error {
			close(started)
			<-ctx.Done()
			time.Sleep(30 * time.Millisecond)
			finished.Store(true)
			return ctx.Err()
		},
	})
	go ops.onlyDispatch(t)(newFakeDelivery(t, "invoice.created", "e1"))
	<-started
	cancel()
	if !finished.Load() {
		t.Error("Cancel returned while its handler was still running")
	}
}

// Cancel may be called again, and concurrently, without blocking or
// panicking.
func TestCancel_IsIdempotent(t *testing.T) {
	cancel := subscribeWith(t, &fakeOps{}, events.Subscription{Patterns: []string{"invoice.created"}, Handler: noopHandler})
	done := make(chan struct{})
	go func() { cancel(); close(done) }()
	cancel()
	<-done
	cancel()
}

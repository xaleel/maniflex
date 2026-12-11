package redis

// EVT-5 / EVT-12 regression tests. Every wildcard subscription reads the one
// hub stream, and Group defaults to "default", so two wildcard subscriptions
// joined the same consumer group: Redis handed each hub entry to one of them,
// and the one whose patterns did not match acknowledged and discarded it. The
// Bus now refuses a second subscription that would share a stream's consumer
// group with one already running on it.
//
// Also covered: a subscription mixing exact and wildcard patterns read the
// typed streams and the hub and so received its exact types twice, and a
// "?" or "[" pattern read a typed stream named after its literal text, which
// nothing ever writes to.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

func fakeBus(ops streamOps) *Bus {
	return &Bus{ops: ops, prefix: "test", opts: Options{
		ConsumerName:  "test-consumer",
		ClaimMinIdle:  time.Minute,
		ClaimInterval: time.Hour,
	}}
}

func mustSubscribe(t *testing.T, b *Bus, sub events.Subscription) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), sub)
	if err != nil {
		t.Fatalf("Subscribe(%v, group %q): %v", sub.Patterns, sub.Group, err)
	}
	t.Cleanup(cancel)
	return cancel
}

func patterns(p ...string) events.Subscription {
	return events.Subscription{Patterns: p, Handler: noopHandler}
}

// TestSubscribe_RefusesSecondWildcardSubscriptionInSameGroup is the EVT-5
// scenario: two handlers with different wildcard patterns and no Group.
func TestSubscribe_RefusesSecondWildcardSubscriptionInSameGroup(t *testing.T) {
	b := fakeBus(newStreamFake())
	mustSubscribe(t, b, patterns("invoice.*"))

	_, err := b.Subscribe(context.Background(), patterns("order.*"))
	if err == nil {
		t.Fatal("second wildcard subscription in group \"default\" was accepted; it would ack away the first one's events")
	}
	for _, want := range []string{`"test:*"`, `"default"`, "Group"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

// TestSubscribe_RefusesSecondExactSubscriptionOnSameStream: two handlers for
// one type in one group would each see half its events.
func TestSubscribe_RefusesSecondExactSubscriptionOnSameStream(t *testing.T) {
	b := fakeBus(newStreamFake())
	mustSubscribe(t, b, patterns("invoice.created"))

	if _, err := b.Subscribe(context.Background(), patterns("invoice.created", "invoice.paid")); err == nil {
		t.Fatal("second subscription on test:invoice.created in the same group was accepted")
	}
}

// TestSubscribe_DistinctGroupsShareAStream (MUST STILL WORK): the fix the
// error asks for is accepted, and each group reads the hub on its own.
func TestSubscribe_DistinctGroupsShareAStream(t *testing.T) {
	b := fakeBus(newStreamFake())
	a := patterns("invoice.*")
	a.Group = "invoices"
	o := patterns("order.*")
	o.Group = "orders"
	mustSubscribe(t, b, a)
	mustSubscribe(t, b, o)
}

// TestSubscribe_DifferentStreamsShareAGroup (MUST STILL WORK): exact
// subscriptions on different types read different streams, so one Group is
// fine for both.
func TestSubscribe_DifferentStreamsShareAGroup(t *testing.T) {
	b := fakeBus(newStreamFake())
	mustSubscribe(t, b, patterns("invoice.created"))
	mustSubscribe(t, b, patterns("order.created"))
}

// TestSubscribe_SeveralWildcardsInOneSubscription (MUST STILL WORK): a
// subscription's own patterns never conflict with each other.
func TestSubscribe_SeveralWildcardsInOneSubscription(t *testing.T) {
	b := fakeBus(newStreamFake())
	mustSubscribe(t, b, patterns("invoice.*", "order.*"))
}

// TestSubscribe_CancelReleasesTheGroup: after Cancel returns, the group can
// be subscribed again at once. Looped because a release left to a background
// goroutine usually wins the race, and the guarantee is that it always does.
func TestSubscribe_CancelReleasesTheGroup(t *testing.T) {
	b := fakeBus(newStreamFake())
	for i := range 100 {
		cancel, err := b.Subscribe(context.Background(), patterns("invoice.*"))
		if err != nil {
			t.Fatalf("iteration %d: Subscribe right after Cancel: %v", i, err)
		}
		cancel()
	}
}

// TestSubscribe_EndedContextReleasesTheGroup: a subscription stopped by its
// ctx rather than Cancel does not hold its group for ever.
func TestSubscribe_EndedContextReleasesTheGroup(t *testing.T) {
	b := fakeBus(newStreamFake())
	ctx, stop := context.WithCancel(context.Background())
	cancel, err := b.Subscribe(ctx, patterns("invoice.*"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	stop()

	eventually(t, "the group released after ctx ended", func() bool {
		c, err := b.Subscribe(context.Background(), patterns("order.*"))
		if err != nil {
			return false
		}
		t.Cleanup(c)
		return true
	})
}

// recordingSub counts deliveries per event ID.
func recordingSub(p ...string) (events.Subscription, func(id string) int) {
	var mu sync.Mutex
	got := map[string]int{}
	sub := events.Subscription{Patterns: p, Handler: func(_ context.Context, e events.Event) error {
		mu.Lock()
		got[e.ID]++
		mu.Unlock()
		return nil
	}}
	return sub, func(id string) int {
		mu.Lock()
		defer mu.Unlock()
		return got[id]
	}
}

// TestSubscribe_MixedPatternsDeliverOnce: an event of an exact type is written
// to its own stream and to the hub, and a subscription that also has a
// wildcard used to read both and handle it twice.
func TestSubscribe_MixedPatternsDeliverOnce(t *testing.T) {
	ops := newStreamFake()
	m := msg("1-1", "invoice.created")
	ops.push("test:invoice.created", m)
	ops.push("test:*", m)
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.created", "order.*")
	mustSubscribe(t, b, sub)

	eventually(t, "the hub entry acked", func() bool { return len(ops.ackedIDs()) > 0 })
	time.Sleep(20 * time.Millisecond) // room for a second delivery, were there one
	if n := delivered("ev-1-1"); n != 1 {
		t.Fatalf("invoice.created delivered %d times, want 1", n)
	}
	if n := ops.readStreams()["test:invoice.created"]; n != 0 {
		t.Fatalf("typed stream read %d times by a subscription that reads the hub", n)
	}
}

// TestSubscribe_ExactPatternsReadTheirOwnStreams (MUST STILL WORK): without a
// wildcard, nothing changes: each exact pattern reads its own stream.
func TestSubscribe_ExactPatternsReadTheirOwnStreams(t *testing.T) {
	ops := newStreamFake()
	ops.push("test:invoice.created", msg("1-1", "invoice.created"))
	ops.push("test:order.created", msg("2-1", "order.created"))
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.created", "order.created")
	mustSubscribe(t, b, sub)

	eventually(t, "both events delivered", func() bool {
		return delivered("ev-1-1") == 1 && delivered("ev-2-1") == 1
	})
	if n := ops.readStreams()["test:*"]; n != 0 {
		t.Fatalf("hub read %d times by a subscription with no wildcard", n)
	}
}

// TestSubscribe_QuestionMarkPatternReadsTheHub: "?" is a glob like "*", and
// used to be looked up as a literal stream name nothing writes to.
func TestSubscribe_QuestionMarkPatternReadsTheHub(t *testing.T) {
	ops := newStreamFake()
	ops.push("test:*", msg("1-1", "invoice.created"))
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.?reated")
	mustSubscribe(t, b, sub)

	eventually(t, "the event delivered from the hub", func() bool { return delivered("ev-1-1") == 1 })
}

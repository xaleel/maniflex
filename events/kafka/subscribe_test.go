package kafka

// Audit EVT-7: Publish writes each event to its type's topic only, yet a
// wildcard pattern, and the empty Patterns that default to "*", read a topic
// named after the pattern's literal text ("app.*", "app.invoice.*"). Nothing
// publishes there, and "*" is not even a legal topic name, so the shortest
// possible subscription delivered nothing while its read loop logged what
// looked like a broker outage. Subscribe now refuses them.
//
// Audit EVT-12: subscriptions with the same Group on the same topic split its
// partitions, so two handlers for one event type in one process each saw part
// of the events. Subscribe now refuses the second.
//
//	go test ./events/kafka/ -run TestSubscribe

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	kafkago "github.com/segmentio/kafka-go"

	"github.com/xaleel/maniflex/events"
)

func nopHandler(context.Context, events.Event) error { return nil }

func subscribe(t *testing.T, b *Bus, group string, patterns ...string) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Group: group, Patterns: patterns, Handler: nopHandler,
	})
	if err != nil {
		t.Fatalf("Subscribe(%q, %v): %v", group, patterns, err)
	}
	t.Cleanup(cancel)
	return cancel
}

// Every reader here is a consumer-group member, so a Broadcast subscription
// would share its events like any other. It is refused instead.
func TestSubscribe_RefusesBroadcast(t *testing.T) {
	b, f := fakeBus(t)
	_, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created"}, Broadcast: true, Handler: nopHandler,
	})
	if err == nil {
		t.Fatal("a Broadcast subscription was accepted")
	}
	if !strings.Contains(err.Error(), "Broadcast") {
		t.Errorf("error %q does not name Broadcast", err)
	}
	if got := f.topics(); len(got) != 0 {
		t.Errorf("the refused subscription started readers on %v", got)
	}
}

func TestSubscribe_RefusesWildcardPatterns(t *testing.T) {
	for _, patterns := range [][]string{
		{"*"},
		{"invoice.*"},
		{"invoice.?reated"},
		{"invoice.[cu]reated"},
		{"invoice.created", "order.*"},
	} {
		b, f := fakeBus(t)
		_, err := b.Subscribe(context.Background(), events.Subscription{Patterns: patterns, Handler: nopHandler})
		if err == nil {
			t.Errorf("Subscribe(%v) succeeded; it reads a topic nothing publishes to and delivers nothing", patterns)
			continue
		}
		if wild := patterns[len(patterns)-1]; !strings.Contains(err.Error(), wild) {
			t.Errorf("Subscribe(%v) error %q does not name the pattern %q", patterns, err, wild)
		}
		if got := f.topics(); len(got) != 0 {
			t.Errorf("Subscribe(%v) was refused but started readers on %v", patterns, got)
		}
	}
}

// The zero-value subscription is "every event" on the other adapters. Here it
// read "app.*" and logged read failures forever.
func TestSubscribe_RefusesEmptyPatterns(t *testing.T) {
	b, f := fakeBus(t)
	_, err := b.Subscribe(context.Background(), events.Subscription{Handler: nopHandler})
	if err == nil {
		t.Fatal("Subscribe with no Patterns succeeded; it delivers nothing")
	}
	if !strings.Contains(err.Error(), "Patterns") {
		t.Errorf("error %q does not say Patterns is what is missing", err)
	}
	if got := f.topics(); len(got) != 0 {
		t.Errorf("refused, but started readers on %v", got)
	}
}

// MUST STILL WORK: exact patterns read their own topics, with the bus's
// brokers and dialer, in the default group.
func TestSubscribe_ExactPatternsReadTheirTopics(t *testing.T) {
	b, f := fakeBus(t)
	subscribe(t, b, "", "invoice.created", "order.created")

	got := f.topics()
	slices.Sort(got)
	if want := []string{"app.invoice.created", "app.order.created"}; !slices.Equal(got, want) {
		t.Fatalf("readers on %v, want %v", got, want)
	}
	for _, r := range f.all() {
		if r.cfg.GroupID != "default" {
			t.Errorf("reader on %s joins group %q, want the default", r.cfg.Topic, r.cfg.GroupID)
		}
		if r.cfg.Dialer != b.dialer || !slices.Equal(r.cfg.Brokers, b.brokers) {
			t.Errorf("reader on %s does not use the bus's brokers and dialer", r.cfg.Topic)
		}
	}
}

// MUST STILL WORK: a matching event reaches the handler and its offset is
// committed.
func TestSubscribe_DeliversAndCommits(t *testing.T) {
	b, f := fakeBus(t)
	got := make(chan events.Event, 1)
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"invoice.created"},
		Handler: func(_ context.Context, e events.Event) error {
			got <- e
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	r := f.reader(t, "app.invoice.created")
	off := r.pushEvent(t, events.Event{ID: "e1", Type: "invoice.created"})
	if e := <-got; e.ID != "e1" {
		t.Fatalf("handler got %q, want e1", e.ID)
	}
	eventually(t, "the offset to be committed", func() bool {
		c, ok := r.lastCommitted()
		return ok && c == off
	})
}

func TestSubscribe_DuplicatePatternReadsOnce(t *testing.T) {
	b, f := fakeBus(t)
	subscribe(t, b, "", "invoice.created", "invoice.created")
	if got := f.topics(); len(got) != 1 {
		t.Errorf("readers on %v: a repeated pattern started a second reader in the same group", got)
	}
}

func TestSubscribe_RefusesSecondSubscriptionOnSameTopicAndGroup(t *testing.T) {
	b, f := fakeBus(t)
	subscribe(t, b, "", "invoice.created")

	_, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"order.created", "invoice.created"}, Handler: nopHandler,
	})
	if err == nil {
		t.Fatal("a second subscription in the same group on the same topic was accepted; " +
			"Kafka splits the partitions and each handler sees part of the events")
	}
	for _, want := range []string{"app.invoice.created", `"default"`, "Group"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
	if got := f.topics(); len(got) != 1 {
		t.Errorf("refused, but readers now run on %v", got)
	}
}

// A refused subscription holds nothing, so the topic it did not share is still
// free for the next one.
func TestSubscribe_RefusalHoldsNothing(t *testing.T) {
	b, _ := fakeBus(t)
	subscribe(t, b, "", "invoice.created")
	if cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"order.created", "invoice.created"}, Handler: nopHandler,
	}); err == nil {
		cancel()
	}
	subscribe(t, b, "", "order.created")
}

func TestSubscribe_DistinctGroupsShareATopic(t *testing.T) {
	b, _ := fakeBus(t)
	subscribe(t, b, "billing", "invoice.created")
	subscribe(t, b, "audit", "invoice.created")
}

func TestSubscribe_DifferentTopicsShareAGroup(t *testing.T) {
	b, _ := fakeBus(t)
	subscribe(t, b, "", "invoice.created")
	subscribe(t, b, "", "order.created")
}

// Cancel returns once the readers are closed and the pair released, so a
// successor can subscribe at once: a restart of one handler must not need a
// retry loop.
func TestSubscribe_CancelReleasesTheGroup(t *testing.T) {
	b, f := fakeBus(t)
	for i := range 100 {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{"invoice.created", "order.created"}, Handler: nopHandler,
		})
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		cancel()
	}
	for _, r := range f.all() {
		if !r.isClosed() {
			t.Fatalf("reader on %s still open after Cancel returned", r.cfg.Topic)
		}
	}
}

func TestSubscribe_EndedContextReleasesTheGroup(t *testing.T) {
	b, _ := fakeBus(t)
	ctx, end := context.WithCancel(context.Background())
	if _, err := b.Subscribe(ctx, events.Subscription{Patterns: []string{"invoice.created"}, Handler: nopHandler}); err != nil {
		t.Fatal(err)
	}
	end()
	eventually(t, "the group to be released after ctx ended", func() bool {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{"invoice.created"}, Handler: nopHandler,
		})
		if err != nil {
			return false
		}
		cancel()
		return true
	})
}

// The reader leaves the consumer group when it closes, so the pair is released
// only after: a successor joining while the old member is still in the group
// would trigger a rebalance between the two.
func TestSubscribe_ReaderClosesBeforeTheGroupIsReleased(t *testing.T) {
	b, f := fakeBus(t)
	var releasedEarly atomic.Bool
	f.onClose = func(cfg kafkago.ReaderConfig) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.held[cfg.Topic+"\x00"+cfg.GroupID] {
			releasedEarly.Store(true)
		}
	}
	cancel := subscribe(t, b, "", "invoice.created", "order.created")
	cancel()
	if releasedEarly.Load() {
		t.Error("the group was released before a reader closed")
	}
}

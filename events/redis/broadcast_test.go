package redis

// A Broadcast subscription reads its streams with XREAD rather than a consumer
// group, so that every one of them, on every replica, receives every entry:
// what realtime.Hub needs, whose replicas each serve their own clients. Redis
// keeps nothing for it: no group, no consumer, nothing to acknowledge.
//
//	go test ./events/redis/ -run TestBroadcast

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/xaleel/maniflex/events"
)

// broadcastFake models the group-less reads over streams that keep their
// entries, as Redis's do: Read returns what is after the ID it is given, and
// LastID the newest entry. It records every call, and its streamOps half
// records any use of a consumer group, which a broadcast subscription must not
// make. Entry IDs are "<n>-0", pushed in increasing order.
type broadcastFake struct {
	mu sync.Mutex

	log     map[string][]goredis.XMessage
	lastErr []error // returned by successive LastID calls while they last
	readErr []error // returned by successive Read calls while they last

	lookups   []string // streams passed to LastID
	readAfter []string // "stream after" of each Read
	groupUse  []string // streamOps calls
}

func newBroadcastFake() *broadcastFake {
	return &broadcastFake{log: map[string][]goredis.XMessage{}}
}

func (f *broadcastFake) push(stream string, msgs ...goredis.XMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log[stream] = append(f.log[stream], msgs...)
}

// failNextRead makes the next Read fail with err.
func (f *broadcastFake) failNextRead(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr = append(f.readErr, err)
}

// seq is the number before the dash of an entry ID.
func seq(id string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSuffix(id, "-0"))
	if err != nil || !strings.HasSuffix(id, "-0") {
		return 0, errors.New("ERR Invalid stream ID specified as stream command argument")
	}
	return n, nil
}

func (f *broadcastFake) LastID(_ context.Context, stream string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, stream)
	if len(f.lastErr) > 0 {
		err := f.lastErr[0]
		f.lastErr = f.lastErr[1:]
		return "", err
	}
	if l := f.log[stream]; len(l) > 0 {
		return l[len(l)-1].ID, nil
	}
	return "0-0", nil
}

func (f *broadcastFake) Read(ctx context.Context, stream, after string, _ int64, _ time.Duration) ([]goredis.XStream, error) {
	f.mu.Lock()
	f.readAfter = append(f.readAfter, stream+" "+after)
	if len(f.readErr) > 0 {
		err := f.readErr[0]
		f.readErr = f.readErr[1:]
		f.mu.Unlock()
		return nil, err
	}
	from, err := seq(after)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	var out []goredis.XMessage
	for _, m := range f.log[stream] {
		if n, _ := seq(m.ID); n > from {
			out = append(out, m)
		}
	}
	f.mu.Unlock()
	if len(out) > 0 {
		return []goredis.XStream{{Stream: stream, Messages: out}}, nil
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Millisecond):
	}
	return nil, goredis.Nil
}

func (f *broadcastFake) EnsureGroup(_ context.Context, stream, group string) error {
	f.used("EnsureGroup " + stream + " " + group)
	return nil
}

func (f *broadcastFake) ReadGroup(ctx context.Context, stream, group, _ string, _ int64, _ time.Duration) ([]goredis.XStream, error) {
	f.used("ReadGroup " + stream + " " + group)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Millisecond):
	}
	return nil, goredis.Nil
}

func (f *broadcastFake) AutoClaim(_ context.Context, stream, group, _ string, _ time.Duration, _ string, _ int64) ([]goredis.XMessage, string, error) {
	f.used("AutoClaim " + stream + " " + group)
	return nil, "0-0", nil
}

func (f *broadcastFake) Ack(_ context.Context, stream, group, id string) error {
	f.used("Ack " + stream + " " + group + " " + id)
	return nil
}

func (f *broadcastFake) used(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupUse = append(f.groupUse, call)
}

func (f *broadcastFake) snapshot() (lookups, reads, groupUse []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lookups), slices.Clone(f.readAfter), slices.Clone(f.groupUse)
}

// broadcastBus returns a Bus on f with the reclaim sweep firing often, so a
// broadcast subscription that started one would be caught.
func broadcastBus(f *broadcastFake) *Bus {
	b := busWith(f)
	b.bcast = f
	return b
}

// gather collects what a handler receives.
type gather struct {
	mu  sync.Mutex
	ids []string
}

func (g *gather) handle(_ context.Context, e events.Event) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ids = append(g.ids, e.ID)
	return nil
}

func (g *gather) got() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.ids)
}

func broadcast(t *testing.T, b *Bus, h events.Handler, patterns ...string) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns:  patterns,
		Broadcast: true,
		Handler:   h,
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	return cancel
}

func TestBroadcast_ReadsWithoutAGroup(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	var g gather
	broadcast(t, b, g.handle, "invoice.*")

	f.push(b.hubKey(), msg("1-0", "invoice.paid"), msg("2-0", "invoice.void"))
	eventually(t, "2 deliveries", func() bool { return len(g.got()) == 2 })

	// Long enough for the reclaim sweep (every 10ms here) to have run, had a
	// broadcast subscription started one.
	time.Sleep(30 * time.Millisecond)
	if _, _, use := f.snapshot(); len(use) > 0 {
		t.Errorf("a broadcast subscription used a consumer group: %v", use)
	}
}

// What the stream held before Subscribe is not delivered; what is published
// after it returns is.
func TestBroadcast_StartsAtTheNewestEntry(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	f.push(b.hubKey(), msg("40-0", "invoice.paid"), msg("41-0", "invoice.paid"))
	var g gather
	broadcast(t, b, g.handle, "*")

	// Looked up before Subscribe returned, so an event published once it has
	// is after the ID the reader starts from.
	if lookups, _, _ := f.snapshot(); !slices.Equal(lookups, []string{b.hubKey()}) {
		t.Fatalf("LastID calls when Subscribe returned: %v, want one for the hub", lookups)
	}
	f.push(b.hubKey(), msg("42-0", "invoice.paid"))
	eventually(t, "a delivery", func() bool { return len(g.got()) > 0 })
	time.Sleep(10 * time.Millisecond)
	if got := g.got(); !slices.Equal(got, []string{"ev-42-0"}) {
		t.Errorf("delivered %v, want only ev-42-0", got)
	}
}

// Each read carries on after the last entry the previous one returned, so
// every entry is delivered once.
func TestBroadcast_ResumesAfterTheLastEntryRead(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	var g gather
	broadcast(t, b, g.handle, "*")

	f.push(b.hubKey(), msg("6-0", "invoice.paid"), msg("7-0", "invoice.paid"))
	eventually(t, "2 deliveries", func() bool { return len(g.got()) == 2 })
	f.push(b.hubKey(), msg("8-0", "invoice.paid"))
	eventually(t, "3 deliveries", func() bool { return len(g.got()) == 3 })
	time.Sleep(10 * time.Millisecond)
	got := g.got()
	slices.Sort(got)
	if want := []string{"ev-6-0", "ev-7-0", "ev-8-0"}; !slices.Equal(got, want) {
		t.Errorf("delivered %v, want %v", got, want)
	}
}

// A failed read is retried from the same place, so what was published around
// the failure is delivered once: not lost to a fresh lookup, not repeated.
func TestBroadcast_FailedReadResumesFromTheSameEntry(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	var g gather
	broadcast(t, b, g.handle, "*")

	f.push(b.hubKey(), msg("3-0", "invoice.paid"))
	eventually(t, "1 delivery", func() bool { return len(g.got()) == 1 })
	f.failNextRead(errors.New("connection reset"))
	f.push(b.hubKey(), msg("4-0", "invoice.paid"))
	eventually(t, "2 deliveries", func() bool { return len(g.got()) >= 2 })
	time.Sleep(10 * time.Millisecond)
	if got := g.got(); !slices.Equal(got, []string{"ev-3-0", "ev-4-0"}) {
		t.Errorf("delivered %v, want ev-3-0 then ev-4-0, once each", got)
	}
}

// Redis that cannot be reached when Subscribe runs does not fail it: the
// reader looks the start up itself before its first read.
func TestBroadcast_FailedLookupIsLeftToTheReader(t *testing.T) {
	f := newBroadcastFake()
	f.lastErr = []error{errors.New("connection refused")}
	b := broadcastBus(f)
	f.push(b.hubKey(), msg("9-0", "invoice.paid"))
	broadcast(t, b, func(context.Context, events.Event) error { return nil }, "*")

	eventually(t, "a read", func() bool { _, reads, _ := f.snapshot(); return len(reads) > 0 })
	lookups, reads, _ := f.snapshot()
	if len(lookups) != 2 {
		t.Errorf("LastID called %d times, want 2 (Subscribe's, then the reader's)", len(lookups))
	}
	if reads[0] != b.hubKey()+" 9-0" {
		t.Errorf("first read %q, want it after 9-0", reads[0])
	}
}

func TestBroadcast_DiscardsAreNotAcknowledged(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	var g gather
	broadcast(t, b, g.handle, "invoice.paid")

	bad := goredis.XMessage{ID: "1-0", Values: map[string]any{"payload": "{not json"}}
	f.push(b.key("invoice.paid"), bad, msg("2-0", "order.placed"), msg("3-0", "invoice.paid"))
	eventually(t, "1 deliveries", func() bool { return len(g.got()) == 1 })
	time.Sleep(10 * time.Millisecond)
	if _, _, use := f.snapshot(); len(use) > 0 {
		t.Errorf("a broadcast subscription acknowledged entries: %v", use)
	}
}

// Exact patterns read their typed streams, as a group subscription does.
func TestBroadcast_ExactPatternsReadTheirStreams(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	broadcast(t, b, func(context.Context, events.Event) error { return nil }, "invoice.paid", "order.placed")

	lookups, _, _ := f.snapshot()
	slices.Sort(lookups)
	if want := []string{b.key("invoice.paid"), b.key("order.placed")}; !slices.Equal(lookups, want) {
		t.Errorf("streams %v, want %v", lookups, want)
	}
}

// Nothing is held, so any number of broadcast subscriptions run beside each
// other and beside the group subscription on the same stream.
func TestBroadcast_IsNeverRefused(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	noop := func(context.Context, events.Event) error { return nil }
	broadcast(t, b, noop, "*")
	broadcast(t, b, noop, "*")
	cancel, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noop})
	if err != nil {
		t.Fatalf("a group subscription beside broadcast ones was refused: %v", err)
	}
	cancel()
}

// MUST STILL WORK: the group subscription still refuses a second one in its
// group after broadcast ones have come and gone.
func TestBroadcast_GroupRefusalStillHolds(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	noop := func(context.Context, events.Event) error { return nil }
	broadcast(t, b, noop, "*")()
	first, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noop})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer first()
	if _, err := b.Subscribe(context.Background(), events.Subscription{Patterns: []string{"*"}, Handler: noop}); err == nil {
		t.Error("a second subscription in the default group was accepted")
	}
}

func TestBroadcast_CancelStopsTheReader(t *testing.T) {
	f := newBroadcastFake()
	b := broadcastBus(f)
	cancel := broadcast(t, b, func(context.Context, events.Event) error { return nil }, "*")
	eventually(t, "a read", func() bool { _, reads, _ := f.snapshot(); return len(reads) > 0 })
	cancel()

	_, before, _ := f.snapshot()
	time.Sleep(20 * time.Millisecond)
	if _, after, _ := f.snapshot(); len(after) != len(before) {
		t.Errorf("%d reads after Cancel returned", len(after)-len(before))
	}
}

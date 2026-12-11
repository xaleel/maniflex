package nats

// What the dispatch acknowledges, and when. nats.go acknowledged every message
// as soon as the callback returned, which is as soon as the handler goroutine
// started, because the adapter never passed ManualAck; the server tests show
// that end to end. These pin the adapter's half: ack after a settled delivery
// only, progress reports while a handler runs, and nothing after the ack.
//
// Audit EVT-13: undecodable and non-matching messages were acknowledged
// without a word. They are now logged at WARN, rate-limited per subscription
// and per reason.
//
//	go test ./events/nats/ -run 'TestDelivery|TestDiscard'

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

type fakeDelivery struct {
	body     []byte
	subj     string
	acks     atomic.Int32
	progress atomic.Int32

	mu            sync.Mutex
	progressAfter int // progress reports after the first ack
}

func (d *fakeDelivery) data() []byte    { return d.body }
func (d *fakeDelivery) subject() string { return d.subj }
func (d *fakeDelivery) seq() uint64     { return 7 }

func (d *fakeDelivery) ack() error {
	d.acks.Add(1)
	return nil
}

func (d *fakeDelivery) inProgress() error {
	d.progress.Add(1)
	if d.acks.Load() > 0 {
		d.mu.Lock()
		d.progressAfter++
		d.mu.Unlock()
	}
	return nil
}

func newFakeDelivery(t *testing.T, typ, id string) *fakeDelivery {
	t.Helper()
	b, err := json.Marshal(events.Event{ID: id, Type: typ})
	if err != nil {
		t.Fatal(err)
	}
	return &fakeDelivery{body: b, subj: typ}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDelivery_AckFollowsTheHandler(t *testing.T) {
	ops := &fakeOps{}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	subscribeWith(t, ops, events.Subscription{
		Patterns: []string{"invoice.created"},
		Handler: func(context.Context, events.Event) error {
			close(started)
			<-release
			return nil
		},
	})
	// After subscribeWith's, so it runs first: Cancel waits for the handler.
	t.Cleanup(free)
	d := newFakeDelivery(t, "invoice.created", "e1")
	ops.onlyDispatch(t)(d)
	<-started
	if n := d.acks.Load(); n != 0 {
		t.Fatalf("acknowledged %d time(s) while the handler was running", n)
	}
	free()
	eventually(t, "the settled message to be acknowledged", func() bool { return d.acks.Load() == 1 })
}

// A delivery abandoned by a cancellation is not settled, so it is left for the
// server to redeliver.
func TestDelivery_UnsettledIsNotAcknowledged(t *testing.T) {
	ops := &fakeOps{}
	failed := make(chan struct{}, 1)
	cancel := subscribeWith(t, ops, events.Subscription{
		Patterns: []string{"invoice.created"},
		MaxRetry: 1,
		Backoff:  func(int) time.Duration { return time.Hour },
		Handler: func(context.Context, events.Event) error {
			failed <- struct{}{}
			return errors.New("transient")
		},
	})
	d := newFakeDelivery(t, "invoice.created", "e1")
	ops.onlyDispatch(t)(d)
	<-failed
	cancel()
	if n := d.acks.Load(); n != 0 {
		t.Errorf("an abandoned delivery was acknowledged %d time(s); it would never come back", n)
	}
}

func TestDelivery_RunningHandlerReportsProgress(t *testing.T) {
	ops := &fakeOps{ackWait: 40 * time.Millisecond}
	subscribeWith(t, ops, events.Subscription{
		Patterns: []string{"invoice.created"},
		Handler: func(context.Context, events.Event) error {
			time.Sleep(150 * time.Millisecond)
			return nil
		},
	})
	d := newFakeDelivery(t, "invoice.created", "e1")
	ops.onlyDispatch(t)(d)
	eventually(t, "the message to be acknowledged", func() bool { return d.acks.Load() == 1 })
	if n := d.progress.Load(); n < 3 {
		t.Errorf("%d progress reports over 150ms with a 40ms AckWait, want one every 20ms", n)
	}
	time.Sleep(60 * time.Millisecond)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.progressAfter != 0 {
		t.Errorf("%d progress reports after the acknowledgement", d.progressAfter)
	}
}

// MUST STILL WORK: a handler faster than half the AckWait sends no progress
// reports, so the common case costs nothing extra.
func TestDelivery_FastHandlerSendsNoProgress(t *testing.T) {
	ops := &fakeOps{ackWait: time.Second}
	subscribeWith(t, ops, events.Subscription{Patterns: []string{"invoice.created"}, Handler: noopHandler})
	d := newFakeDelivery(t, "invoice.created", "e1")
	ops.onlyDispatch(t)(d)
	eventually(t, "the message to be acknowledged", func() bool { return d.acks.Load() == 1 })
	if n := d.progress.Load(); n != 0 {
		t.Errorf("%d progress reports for a handler that finished at once", n)
	}
}

// With no AckWait known, progress falls back to the server default rather
// than a zero interval, which time.NewTicker refuses with a panic.
func TestDelivery_UnknownAckWaitUsesTheDefault(t *testing.T) {
	d := &fakeDelivery{}
	stop := keepAlive(d, 0)
	stop()
}

// ── discards ────────────────────────────────────────────────────────────────

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type logSink struct {
	mu   sync.Mutex
	recs []logRecord
}

func (s *logSink) Enabled(context.Context, slog.Level) bool { return true }

func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, logRecord{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}

func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func (s *logSink) warns() []logRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logRecord
	for _, r := range s.recs {
		if r.level == slog.LevelWarn {
			out = append(out, r)
		}
	}
	return out
}

func recordLogs(t *testing.T) *logSink {
	t.Helper()
	s := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(s))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return s
}

// dispatcher subscribes group "g" to invoice.created and returns its callback
// and a channel of delivered events.
func dispatcher(t *testing.T) (func(delivery), <-chan events.Event) {
	t.Helper()
	ops := &fakeOps{}
	got := make(chan events.Event, 16)
	subscribeWith(t, ops, events.Subscription{
		Group: "g", Patterns: []string{"invoice.created"},
		Handler: func(_ context.Context, e events.Event) error {
			got <- e
			return nil
		},
	})
	return ops.onlyDispatch(t), got
}

func garbage() *fakeDelivery {
	return &fakeDelivery{body: []byte("{not json"), subj: "invoice.created"}
}

func TestDiscard_UndecodableMessageIsLoggedAndAcked(t *testing.T) {
	logs := recordLogs(t)
	dispatch, got := dispatcher(t)

	d := garbage()
	dispatch(d)

	if d.acks.Load() != 1 {
		t.Error("an undecodable message was not acknowledged; it would be redelivered forever")
	}
	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for an undecodable message, want 1: %+v", len(w), w)
	}
	for k, want := range map[string]any{
		"subject": "invoice.created", "group": "g",
		"durable": durableName("g", "invoice.created"), "stream_seq": uint64(7),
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
	dispatch, got := dispatcher(t)

	d := newFakeDelivery(t, "order.created", "x")
	d.subj = "invoice.created"
	dispatch(d)

	if d.acks.Load() != 1 {
		t.Error("a foreign message was not acknowledged")
	}
	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for a foreign message, want 1: %+v", len(w), w)
	}
	if w[0].attrs["type"] != "order.created" || w[0].attrs["subject"] != "invoice.created" {
		t.Errorf("WARN attrs %v do not name the type and the subject it arrived on", w[0].attrs)
	}
	select {
	case e := <-got:
		t.Errorf("a foreign message reached the handler: %+v", e)
	default:
	}
}

func TestDiscard_SubscriptionLogsOnceForARun(t *testing.T) {
	logs := recordLogs(t)
	dispatch, _ := dispatcher(t)
	for range 5 {
		dispatch(garbage())
	}
	if n := len(logs.warns()); n != 1 {
		t.Errorf("%d WARNs for 5 undecodable messages within a minute, want 1", n)
	}
}

func TestDiscard_ReasonsAreLimitedSeparately(t *testing.T) {
	logs := recordLogs(t)
	dispatch, _ := dispatcher(t)
	dispatch(garbage())
	dispatch(newFakeDelivery(t, "order.created", "x"))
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
	dispatch, got := dispatcher(t)
	d := newFakeDelivery(t, "invoice.created", "ok")
	dispatch(d)
	if e := <-got; e.ID != "ok" {
		t.Fatalf("handler got %q", e.ID)
	}
	eventually(t, "the message to be acknowledged", func() bool { return d.acks.Load() == 1 })
	if w := logs.warns(); len(w) != 0 {
		t.Errorf("a delivered message logged %+v", w)
	}
}

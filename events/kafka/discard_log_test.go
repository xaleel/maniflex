package kafka

// Audit EVT-13: a message that would not decode, or whose type the
// subscription does not list, was committed and skipped without a word, so a
// producer that changed the envelope or a foreign writer on a topic produced a
// consumer that looked healthy while discarding everything. Both are now
// logged at WARN, rate-limited per consumer and per reason, and still
// committed so a poison message cannot stall its partition.
//
//	go test ./events/kafka/ -run 'TestDiscard|TestReadFailure'

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

// consume subscribes to app.invoice.created in group "g" and returns its
// reader and a channel of delivered events.
func consume(t *testing.T) (*fakeReader, <-chan events.Event) {
	t.Helper()
	b, f := fakeBus(t)
	got := make(chan events.Event, 16)
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Group: "g", Patterns: []string{"invoice.created"},
		Handler: func(_ context.Context, e events.Event) error {
			got <- e
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return f.reader(t, "app.invoice.created"), got
}

func waitCommitted(t *testing.T, r *fakeReader, off int64) {
	t.Helper()
	eventually(t, "offset to be committed", func() bool {
		c, ok := r.lastCommitted()
		return ok && c >= off
	})
}

func TestDiscard_UndecodableMessageIsLoggedAndCommitted(t *testing.T) {
	logs := recordLogs(t)
	r, got := consume(t)

	off := r.push([]byte("{not json"))
	waitCommitted(t, r, off)

	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for an undecodable message, want 1: %+v", len(w), w)
	}
	for k, want := range map[string]any{
		"topic": "app.invoice.created", "group": "g", "partition": int64(0), "offset": off,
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

func TestDiscard_ForeignTypeIsLoggedAndCommitted(t *testing.T) {
	logs := recordLogs(t)
	r, got := consume(t)

	off := r.pushEvent(t, events.Event{ID: "x", Type: "order.created"})
	waitCommitted(t, r, off)

	w := logs.warns()
	if len(w) != 1 {
		t.Fatalf("%d WARNs for a foreign message, want 1: %+v", len(w), w)
	}
	if w[0].attrs["type"] != "order.created" || w[0].attrs["topic"] != "app.invoice.created" {
		t.Errorf("WARN attrs %v do not name the type and the topic it was found on", w[0].attrs)
	}
	select {
	case e := <-got:
		t.Errorf("a foreign message reached the handler: %+v", e)
	default:
	}
}

// One reporter per consumer: a topic full of garbage logs one line, not one
// per message.
func TestDiscard_ConsumerLogsOnceForARun(t *testing.T) {
	logs := recordLogs(t)
	r, _ := consume(t)

	var off int64
	for range 5 {
		off = r.push([]byte("garbage"))
	}
	waitCommitted(t, r, off)
	if n := len(logs.warns()); n != 1 {
		t.Errorf("%d WARNs for 5 undecodable messages within a minute, want 1", n)
	}
}

// The two reasons count separately, so a burst of one does not hide the
// other.
func TestDiscard_ReasonsAreLimitedSeparately(t *testing.T) {
	logs := recordLogs(t)
	r, _ := consume(t)

	r.push([]byte("garbage"))
	off := r.pushEvent(t, events.Event{ID: "x", Type: "order.created"})
	waitCommitted(t, r, off)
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

// MUST STILL WORK: a matching message is delivered, committed, and logs
// nothing.
func TestDiscard_MatchingMessageIsQuiet(t *testing.T) {
	logs := recordLogs(t)
	r, got := consume(t)

	off := r.pushEvent(t, events.Event{ID: "ok", Type: "invoice.created"})
	if e := <-got; e.ID != "ok" {
		t.Fatalf("handler got %q", e.ID)
	}
	waitCommitted(t, r, off)
	if w := logs.warns(); len(w) != 0 {
		t.Errorf("a delivered message logged %+v", w)
	}
}

// MUST STILL WORK: a failed read still names the topic it was reading, now
// that the consumer is handed it rather than asking kafka-go's reader.
func TestReadFailure_NamesTheTopic(t *testing.T) {
	logs := recordLogs(t)
	r, _ := consume(t)

	r.errs <- errors.New("connection refused")
	eventually(t, "the read failure to be logged", func() bool { return len(logs.warns()) > 0 })
	if got := logs.warns()[0].attrs["topic"]; got != "app.invoice.created" {
		t.Errorf("topic = %#v, want app.invoice.created", got)
	}
}

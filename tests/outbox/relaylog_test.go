package outbox_test

// EVT-1 regression tests: the relay used to discard every database error, so
// a relay that could not claim, mark or sweep looked identical to one with
// nothing to do. Now a failed poll is logged at WARN and paced by a backoff,
// and a failed row-state update is logged at ERROR with the row id.
//
// Failures are staged with real SQLite: a missing table for the poll, and a
// trigger that aborts one specific UPDATE for the row-state writes (the shape
// a revoked grant or a read-only replica produces).
//
// These tests swap slog.Default and must not run in parallel.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
	"github.com/xaleel/maniflex/events/outbox"
)

type relayLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type relayLogSink struct {
	mu    sync.Mutex
	lines []relayLog
}

func (s *relayLogSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *relayLogSink) Handle(_ context.Context, r slog.Record) error {
	l := relayLog{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool {
		l.attrs[a.Key] = a.Value.Any()
		return true
	})
	s.mu.Lock()
	s.lines = append(s.lines, l)
	s.mu.Unlock()
	return nil
}
func (s *relayLogSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *relayLogSink) WithGroup(string) slog.Handler      { return s }

// matching returns the lines at level whose message contains substr.
func (s *relayLogSink) matching(level slog.Level, substr string) []relayLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []relayLog
	for _, l := range s.lines {
		if l.level == level && strings.Contains(l.msg, substr) {
			out = append(out, l)
		}
	}
	return out
}

func (s *relayLogSink) atOrAbove(level slog.Level) []relayLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []relayLog
	for _, l := range s.lines {
		if l.level >= level {
			out = append(out, l)
		}
	}
	return out
}

func captureRelayLogs(t *testing.T) *relayLogSink {
	t.Helper()
	sink := &relayLogSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

// startRelay runs a relayer in the background until the test ends.
func startRelay(t *testing.T, bus *outbox.Bus, opts outbox.RelayOptions) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		bus.Relay(opts).Start(ctx) //nolint:errcheck
	}()
	t.Cleanup(func() { cancel(); <-stopped })
}

// TestRelayLog_FailedPollIsLogged: a relay that cannot read its table says so.
func TestRelayLog_FailedPollIsLogged(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openRawDB(t) // no Migrate: every claim fails with "no such table"
	startRelay(t, outbox.Wrap(&nopPublisher{}, db, "sqlite"),
		outbox.RelayOptions{PollInterval: time.Millisecond})

	waitFor(t, "a WARN for the failed poll", func() bool {
		return len(logs.matching(slog.LevelWarn, "relay poll failed")) > 0
	})
	l := logs.matching(slog.LevelWarn, "relay poll failed")[0]
	if err, _ := l.attrs["error"].(string); !strings.Contains(err, "no such table") {
		t.Fatalf("WARN carries error %q, want the database's own message", err)
	}
}

// TestRelayLog_FailingPollsBackOff: a dead database is not hit every
// PollInterval. Without the backoff a 1ms relay polls ~300 times in 300ms.
func TestRelayLog_FailingPollsBackOff(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openRawDB(t)
	startRelay(t, outbox.Wrap(&nopPublisher{}, db, "sqlite"),
		outbox.RelayOptions{PollInterval: time.Millisecond})

	time.Sleep(300 * time.Millisecond)
	// Doubling from 1ms reaches ~256ms by the 9th failure.
	if n := len(logs.matching(slog.LevelWarn, "relay poll failed")); n == 0 || n > 40 {
		t.Fatalf("got %d failed polls in 300ms, want a handful (backoff from 1ms)", n)
	}
}

// TestRelayLog_RecoveryResetsTheBackoff: after the database comes back, a new
// failure starts the backoff from the beginning instead of inheriting it.
func TestRelayLog_RecoveryResetsTheBackoff(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openRawDB(t)
	bus := outbox.Wrap(&nopPublisher{}, db, "sqlite")
	startRelay(t, bus, outbox.RelayOptions{PollInterval: time.Millisecond})

	waitFor(t, "three failed polls", func() bool {
		return len(logs.matching(slog.LevelWarn, "relay poll failed")) >= 3
	})
	if err := outbox.Migrate(context.Background(), db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	e := makeEvent("recovered-1")
	if err := bus.Publish(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the event shipping after recovery", shippedRow(t, db, e.ID))

	before := len(logs.matching(slog.LevelWarn, "relay poll failed"))
	if _, err := db.ExecContext(context.Background(), `DROP TABLE event_outbox`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a failed poll after the table is dropped", func() bool {
		return len(logs.matching(slog.LevelWarn, "relay poll failed")) > before
	})
	l := logs.matching(slog.LevelWarn, "relay poll failed")[before]
	if n, _ := l.attrs["attempt"].(int64); n != 1 {
		t.Fatalf("first failure after recovery logged attempt %d, want 1", n)
	}
}

// TestRelayLog_FailedShipIsLoggedWithRowID: a publish that succeeded but could
// not be recorded will be published again, and the operator is told which row.
func TestRelayLog_FailedShipIsLoggedWithRowID(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openTestDB(t)
	if _, err := db.ExecContext(context.Background(), `
		CREATE TRIGGER block_ship BEFORE UPDATE OF shipped_at ON event_outbox
		WHEN NEW.shipped_at IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'ship blocked'); END`); err != nil {
		t.Fatal(err)
	}
	bus := outbox.Wrap(&nopPublisher{}, db, "sqlite")
	if err := bus.Publish(context.Background(), makeEvent("unshippable-1")); err != nil {
		t.Fatal(err)
	}
	startRelay(t, bus, outbox.RelayOptions{PollInterval: time.Millisecond})

	waitFor(t, "an ERROR for the failed ship", func() bool {
		return len(logs.matching(slog.LevelError, "could not mark row shipped")) > 0
	})
	l := logs.matching(slog.LevelError, "could not mark row shipped")[0]
	if id, _ := l.attrs["row_id"].(string); id != "unshippable-1" {
		t.Fatalf("ERROR names row %q, want unshippable-1", id)
	}
}

// TestRelayLog_FailedAttemptRecordIsLogged: the failed-delivery write is
// reported too, not only the ship.
func TestRelayLog_FailedAttemptRecordIsLogged(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openTestDB(t)
	if _, err := db.ExecContext(context.Background(), `
		CREATE TRIGGER block_attempts BEFORE UPDATE OF attempts ON event_outbox
		BEGIN SELECT RAISE(ABORT, 'attempts blocked'); END`); err != nil {
		t.Fatal(err)
	}
	bus := outbox.Wrap(&failingPublisher{err: errors.New("broker down")}, db, "sqlite")
	if err := bus.Publish(context.Background(), makeEvent("uncountable-1")); err != nil {
		t.Fatal(err)
	}
	startRelay(t, bus, outbox.RelayOptions{PollInterval: time.Millisecond})

	waitFor(t, "an ERROR for the failed attempt record", func() bool {
		return len(logs.matching(slog.LevelError, "could not record failed delivery attempt")) > 0
	})
}

// TestRelayLog_HealthyRelayIsQuiet (MUST STILL WORK): ordinary shipping logs
// nothing at WARN or above.
func TestRelayLog_HealthyRelayIsQuiet(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openTestDB(t)
	bus := outbox.Wrap(&recordingPublisher{}, db, "sqlite")
	for _, id := range []string{"quiet-1", "quiet-2", "quiet-3"} {
		if err := bus.Publish(context.Background(), makeEvent(id)); err != nil {
			t.Fatal(err)
		}
	}
	relayUntil(t, bus, outbox.RelayOptions{}, "every event shipping",
		func() bool { return shippedRow(t, db, "quiet-3")() && shippedRow(t, db, "quiet-1")() })

	if got := logs.atOrAbove(slog.LevelWarn); len(got) != 0 {
		t.Fatalf("healthy relay logged %d lines at WARN+: first %q", len(got), got[0].msg)
	}
}

// ctxBlockedPublisher holds every Publish until its ctx ends, like a broker
// call in flight at shutdown.
type ctxBlockedPublisher struct {
	entered chan struct{}
	once    sync.Once
}

func (p *ctxBlockedPublisher) Publish(ctx context.Context, _ events.Event) error {
	p.once.Do(func() { close(p.entered) })
	<-ctx.Done()
	return ctx.Err()
}
func (p *ctxBlockedPublisher) PublishBatch(ctx context.Context, _ []events.Event) error {
	return p.Publish(ctx, events.Event{})
}
func (p *ctxBlockedPublisher) Close() error { return nil }

// TestRelayLog_ShutdownMidBatchIsQuiet (MUST STILL WORK): stopping the relay
// while a publish is in flight cancels the rest of the batch; none of the
// resulting ctx errors is reported as a failure.
func TestRelayLog_ShutdownMidBatchIsQuiet(t *testing.T) {
	logs := captureRelayLogs(t)
	db := openTestDB(t)
	pub := &ctxBlockedPublisher{entered: make(chan struct{})}
	bus := outbox.Wrap(pub, db, "sqlite")
	for _, id := range []string{"inflight-1", "inflight-2", "inflight-3"} {
		if err := bus.Publish(context.Background(), makeEvent(id)); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		bus.Relay(outbox.RelayOptions{PollInterval: time.Millisecond}).Start(ctx) //nolint:errcheck
	}()
	select {
	case <-pub.entered:
	case <-time.After(relayCeiling):
		t.Fatal("relay never started publishing")
	}
	cancel()
	<-stopped

	if got := logs.atOrAbove(slog.LevelWarn); len(got) != 0 {
		t.Fatalf("shutdown logged %d lines at WARN+: first %q", len(got), got[0].msg)
	}
}

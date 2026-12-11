package outbox

// Internal tests for the parts of the relay a black-box test cannot reach in
// reasonable time: the ERROR at the poll backoff's ceiling (30s away with the
// real bounds), the sweep (at most once a minute) and relayBackoff's values
// past attempt 35. Everything observable through a real database lives in
// tests/outbox.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

// downDB fails every statement, like a database the relay cannot reach.
type downDB struct{}

func (downDB) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errors.New("db down")
}

func (downDB) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errors.New("db down")
}

type nopPub struct{}

func (nopPub) Publish(context.Context, events.Event) error        { return nil }
func (nopPub) PublishBatch(context.Context, []events.Event) error { return nil }
func (nopPub) Close() error                                       { return nil }

type logLine struct {
	level slog.Level
	msg   string
}

type logSink struct {
	mu    sync.Mutex
	lines []logLine
}

func (s *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	s.lines = append(s.lines, logLine{r.Level, r.Message})
	s.mu.Unlock()
	return nil
}
func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func (s *logSink) count(level slog.Level, substr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, l := range s.lines {
		if l.level == level && strings.Contains(l.msg, substr) {
			n++
		}
	}
	return n
}

// captureSlog swaps the default logger for the test. Not parallel-safe.
func captureSlog(t *testing.T) *logSink {
	t.Helper()
	sink := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

// TestPollFailure_EscalatesOnceAtCeiling: a run of failed polls logs WARN per
// failure and exactly one ERROR, when the backoff first reaches its ceiling.
func TestPollFailure_EscalatesOnceAtCeiling(t *testing.T) {
	logs := captureSlog(t)
	r := Wrap(nopPub{}, downDB{}, "sqlite").Relay(RelayOptions{PollInterval: time.Millisecond})
	r.pollBackoff.Max = 4 * time.Millisecond // the real ceiling is 30s away

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_ = r.Start(ctx)

	if n := logs.count(slog.LevelError, "failing persistently"); n != 1 {
		t.Fatalf("got %d ERROR lines at the ceiling, want exactly 1", n)
	}
	if n := logs.count(slog.LevelWarn, "relay poll failed"); n < 3 {
		t.Fatalf("got %d WARN lines for failed polls, want several", n)
	}
}

// TestSweepFailure_IsLogged: a sweep that cannot delete is reported, not
// discarded.
func TestSweepFailure_IsLogged(t *testing.T) {
	logs := captureSlog(t)
	r := Wrap(nopPub{}, downDB{}, "sqlite").Relay(RelayOptions{RetainShipped: time.Hour})
	r.runSweep(context.Background())

	if n := logs.count(slog.LevelWarn, "sweep of shipped rows failed"); n != 1 {
		t.Fatalf("got %d WARN lines for the failed sweep, want 1", n)
	}
}

// TestSweepFailure_QuietWhenCancelled (MUST STILL WORK): a sweep cut short by
// shutdown is not an error worth reporting.
func TestSweepFailure_QuietWhenCancelled(t *testing.T) {
	logs := captureSlog(t)
	r := Wrap(nopPub{}, downDB{}, "sqlite").Relay(RelayOptions{RetainShipped: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.runSweep(ctx)

	if n := logs.count(slog.LevelWarn, ""); n != 0 {
		t.Fatalf("got %d WARN lines for a sweep cancelled by shutdown, want 0", n)
	}
}

// TestRelayBackoff_SaturatesAtTheCap is the EVT-11 overflow regression: the
// old shift went negative at attempt 35, scheduling the retry in the past.
func TestRelayBackoff_SaturatesAtTheCap(t *testing.T) {
	prev := time.Duration(0)
	for attempt := 1; attempt <= 200; attempt++ {
		d := relayBackoff(attempt)
		if d < time.Second || d > 10*time.Minute {
			t.Fatalf("relayBackoff(%d) = %s, want within [1s, 10m]", attempt, d)
		}
		if d < prev {
			t.Fatalf("relayBackoff(%d) = %s, shorter than attempt %d's %s", attempt, d, attempt-1, prev)
		}
		prev = d
	}
	if d := relayBackoff(35); d != 10*time.Minute {
		t.Fatalf("relayBackoff(35) = %s, want the 10m cap", d)
	}
}

// TestRelayBackoff_EarlyValuesUnchanged (MUST STILL WORK): 1s, 2s, 4s… as before.
func TestRelayBackoff_EarlyValuesUnchanged(t *testing.T) {
	want := map[int]time.Duration{
		0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second,
		10: 512 * time.Second, 11: 10 * time.Minute,
	}
	for attempt, w := range want {
		if d := relayBackoff(attempt); d != w {
			t.Errorf("relayBackoff(%d) = %s, want %s", attempt, d, w)
		}
	}
}

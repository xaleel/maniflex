package rabbitmq

// EVT-10: Close recorded nothing, so the subscriptions it ended read the
// closing connection as a broker drop. A NewWithDialer bus redialed itself
// back to life after Close; a New bus logged "will not reconnect" at ERROR and
// called OnSubscriptionClosed for a shutdown that was asked for; and Publish
// after Close dereferenced the nil publish channel.
//
// A Publish that finds the connection gone also starts a background redial
// now, so a NewWithDialer bus that only publishes recovers too.
//
//	go test ./events/rabbitmq/ -run 'TestClose|TestPublishRedial'

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/xaleel/maniflex/events"
)

func TestClose_DialerBusDoesNotReconnect(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	subscribeGroups(t, b, "a", "b")

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	if n := br.dials(); n != 0 {
		t.Errorf("a closed bus dialed %d times", n)
	}
	if n := br.count(); n != 2 {
		t.Errorf("%d channels opened, want the 2 from Subscribe", n)
	}
}

func TestClose_NewBusDoesNotReportAnOutage(t *testing.T) {
	logs := recordLogs(t)
	reported := make(chan string, 1)
	br := &fakeBroker{}
	b := busOnBroker(br, false, Options{
		OnSubscriptionClosed: func(queue string, _ error) { reported <- queue },
	})
	subscribeGroups(t, b, "a")

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case q := <-reported:
		t.Errorf("Close was reported to OnSubscriptionClosed as an outage on %s", q)
	case <-time.After(50 * time.Millisecond):
	}
	if e := logs.errors(); len(e) != 0 {
		t.Errorf("Close logged at ERROR: %+v", e)
	}
}

// Close stops the subscriptions it ends, so a handler waiting on its context
// returns instead of holding the subscription open.
func TestClose_EndsTheHandlersContext(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	entered, ended := make(chan struct{}), make(chan struct{})
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"*"},
		Handler: func(ctx context.Context, _ events.Event) error {
			close(entered)
			<-ctx.Done()
			close(ended)
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	br.at(0).deliver(t, &fakeAcknowledger{}, 1, events.Event{ID: "e1", Type: "widget.created"})
	<-entered

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the handler's context did not end at Close")
	}
}

// The redial was already dialing when Close ran. The connection it gets back
// is closed rather than installed, and nothing rebuilds on it.
func TestClose_DuringARedialDoesNotReconnect(t *testing.T) {
	dialing, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	br := &fakeBroker{dialHook: func() {
		once.Do(func() { close(dialing) })
		<-finish
	}}
	b := busOnBroker(br, true)
	subscribeGroups(t, b, "a")

	br.latest().Close()
	<-dialing
	// The connection it holds is the dropped one, already closed.
	if err := b.Close(); err != nil && !errors.Is(err, amqp.ErrClosed) {
		t.Fatalf("Close: %v", err)
	}
	close(finish)

	waitFor(t, "the dial to return a connection", func() bool { return br.connCount() == 2 })
	waitFor(t, "the dialed connection to be closed", func() bool { return br.latest().IsClosed() })
	if b.currentConn() == br.latest() {
		t.Error("a connection dialed during Close was installed")
	}
	time.Sleep(20 * time.Millisecond)
	if n := br.count(); n != 1 {
		t.Errorf("%d channels opened, want only the one from Subscribe", n)
	}
}

// A reconnect that starts after Close, from a subscription or a publish redial
// that had not yet seen it, does not dial.
func TestClose_ReconnectAfterCloseDoesNotDial(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := b.reconnect(); !errors.Is(err, ErrBusClosed) {
		t.Errorf("reconnect after Close = %v, want ErrBusClosed", err)
	}
	if n := br.dials(); n != 0 {
		t.Errorf("reconnect after Close dialed %d times", n)
	}
}

// A publish channel reopen that loses the race with Close does not open a
// channel on the closed bus, nor log its failure to.
func TestClose_PublishChannelIsNotReopened(t *testing.T) {
	logs := recordLogs(t)
	b := busOnBroker(&fakeBroker{}, true)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b.reopenPublishChannel()
	if e := logs.errors(); len(e) != 0 {
		t.Errorf("reopening the publish channel after Close logged %+v", e)
	}
}

// MUST STILL WORK: New without a connection is an error, not a panic.
func TestNew_NilConnectionIsAnError(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Error("New(nil) returned no error")
	}
}

// A dialer that returns neither a connection nor an error fails the dial,
// instead of storing a nil connection the bus would dereference.
func TestNewWithDialer_NilConnectionFromTheDialerIsAnError(t *testing.T) {
	dial := ownDialer(func() (*amqp.Connection, error) { return nil, nil })
	if conn, err := dial(); err == nil || conn != nil {
		t.Errorf("dial = (%v, %v), want an error and no connection", conn, err)
	}
}

func TestClose_PublishReturnsErrBusClosed(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := b.Publish(context.Background(), events.Event{ID: "e1", Type: "widget.created"})
	if !errors.Is(err, ErrBusClosed) {
		t.Errorf("Publish after Close = %v, want ErrBusClosed", err)
	}
}

func TestClose_SubscribeReturnsErrBusClosed(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err := b.Subscribe(context.Background(), events.Subscription{
		Handler: func(context.Context, events.Event) error { return nil },
	})
	if !errors.Is(err, ErrBusClosed) {
		t.Errorf("Subscribe after Close = %v, want ErrBusClosed", err)
	}
	if n := br.count(); n != 0 {
		t.Errorf("Subscribe after Close opened %d channels", n)
	}
}

func TestClose_SecondCloseReturnsNil(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	if err := b.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

// MUST STILL WORK: Close closes the connection the bus holds.
func TestClose_ClosesTheConnection(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !br.latest().IsClosed() {
		t.Error("Close left the connection open")
	}
}

// ── background redial for publishing ────────────────────────────────────────

// deadPublisher returns a dialer bus with no subscriptions whose connection
// has dropped.
func deadPublisher(br *fakeBroker) *Bus {
	b := busOnBroker(br, true)
	br.latest().Close()
	return b
}

func TestPublishRedial_DeadConnectionIsRedialedInTheBackground(t *testing.T) {
	br := &fakeBroker{}
	b := deadPublisher(br)

	b.recoverPublishing()

	waitFor(t, "the connection to be redialed", func() bool { return !b.currentConn().IsClosed() })
	if n := br.dials(); n != 1 {
		t.Errorf("dialed %d times, want 1", n)
	}
}

// Ten failed publishes while the broker is down start one redial, not ten
// loops each dialing on its own schedule.
func TestPublishRedial_OneAtATime(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true, Options{ReconnectBackoff: events.ReadBackoff{Min: time.Minute, Max: time.Minute}})
	br.latest().Close()
	br.dialErrs = []error{errBrokerDown, errBrokerDown, errBrokerDown, errBrokerDown, errBrokerDown,
		errBrokerDown, errBrokerDown, errBrokerDown, errBrokerDown, errBrokerDown}
	t.Cleanup(func() { _ = b.Close() })

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(b.recoverPublishing)
	}
	wg.Wait()
	time.Sleep(30 * time.Millisecond)

	if n := br.dials(); n != 1 {
		t.Errorf("ten failed publishes dialed %d times before the first backoff ended, want 1", n)
	}
}

func TestPublishRedial_RetriesUntilTheBrokerIsBack(t *testing.T) {
	br := &fakeBroker{dialErrs: []error{errBrokerDown, errBrokerDown}}
	b := deadPublisher(br)

	b.recoverPublishing()

	waitFor(t, "the connection to be redialed", func() bool { return !b.currentConn().IsClosed() })
	if n := br.dials(); n != 3 {
		t.Errorf("dialed %d times, want 3: two refused, one accepted", n)
	}
}

// Close ends the redial even mid-backoff, rather than leaving it to sleep out
// the delay first.
func TestPublishRedial_StopsAtClose(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true, Options{ReconnectBackoff: events.ReadBackoff{Min: time.Minute, Max: time.Minute}})
	br.latest().Close()
	br.dialErrs = make([]error, 1000)
	for i := range br.dialErrs {
		br.dialErrs[i] = errBrokerDown
	}

	b.recoverPublishing()
	waitFor(t, "the redial to start", func() bool { return br.dials() > 0 })
	if err := b.Close(); err != nil && !errors.Is(err, amqp.ErrClosed) {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, "the redial to stop", func() bool {
		b.runningMu.Lock()
		defer b.runningMu.Unlock()
		return b.redialStop == nil
	})
	n := br.dials()
	time.Sleep(20 * time.Millisecond)
	if m := br.dials(); m != n {
		t.Errorf("the redial kept dialing after Close: %d, then %d", n, m)
	}
}

// MUST STILL WORK: a publish that failed on a live connection only reopens
// its channel, as before.
func TestPublishRedial_LiveConnectionIsNotRedialed(t *testing.T) {
	recordLogs(t) // the fake cannot open the publish channel; that is logged
	br := &fakeBroker{}
	b := busOnBroker(br, true)

	b.recoverPublishing()
	time.Sleep(20 * time.Millisecond)

	if n := br.dials(); n != 0 {
		t.Errorf("a failed publish on a live connection dialed %d times", n)
	}
}

// MUST STILL WORK: a bus built by New does not own its connection and never
// dials.
func TestPublishRedial_NewBusDoesNotRedial(t *testing.T) {
	recordLogs(t)
	br := &fakeBroker{}
	b := busOnBroker(br, false)
	br.latest().Close()

	b.recoverPublishing()

	b.runningMu.Lock()
	running := b.redialStop != nil
	b.runningMu.Unlock()
	if running {
		t.Error("a bus without a dialer started a background redial")
	}
}

// ── log capture ─────────────────────────────────────────────────────────────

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

func (s *logSink) at(level slog.Level) []logRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logRecord
	for _, r := range s.recs {
		if r.level == level {
			out = append(out, r)
		}
	}
	return out
}

func (s *logSink) warns() []logRecord  { return s.at(slog.LevelWarn) }
func (s *logSink) errors() []logRecord { return s.at(slog.LevelError) }

func recordLogs(t *testing.T) *logSink {
	t.Helper()
	s := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(s))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return s
}

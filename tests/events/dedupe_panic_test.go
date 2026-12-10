package events_test

// Audit EVT-4 (High): Dedupe released its claim only when the wrapped handler
// *returned* an error. A panic unwinds straight through the Dedupe frame —
// deliverOnce, one frame up, is what converts it into an error — so the release
// never ran. Attempt 2 then found the ID claimed, returned nil, and
// DeliverWithRetry reported the event settled: never processed, never
// dead-lettered, acknowledged, with a log trail that read "retrying".
//
// The EV-2 tests in dedupe_retry_test.go cover the returned-error path; these
// cover the panic path, which the v0.9 panic recovery promised would take
// "exactly the retry and dead-letter path a returned error takes".
//
//	go test ./tests/events/... -run TestDedupePanic

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
)

// panicky panics on its first n calls, then succeeds.
type panicky struct {
	mu       sync.Mutex
	panicFor int
	calls    int
}

func (h *panicky) handle(context.Context, events.Event) error {
	h.mu.Lock()
	h.calls++
	n := h.calls
	h.mu.Unlock()
	if n <= h.panicFor {
		panic("handler bug")
	}
	return nil
}

func (h *panicky) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// One panic, then success: the retry must run the handler again.
func TestDedupePanic_PanicOnceIsRetried(t *testing.T) {
	store := events.NewInMemoryDedupeStore(10, time.Hour)
	h := &panicky{panicFor: 1}
	sub := events.Subscription{
		Handler:  events.Dedupe(store)(h.handle),
		MaxRetry: 3,
		Backoff:  noBackoff,
	}

	settled := events.DeliverWithRetry(context.Background(), &capturePub{}, sub,
		events.Event{ID: "panic-once", Type: "x", Time: time.Now()})

	if n := h.count(); n != 2 {
		t.Errorf("handler ran %d time(s), want 2: the panic left the dedupe claim held, "+
			"so the retry was dropped as a duplicate", n)
	}
	if !settled {
		t.Error("delivery not settled although the retry succeeded")
	}
}

// A handler that panics every time must exhaust its attempts and dead-letter —
// under EVT-4 attempt 2 returned nil and nothing was ever dead-lettered.
func TestDedupePanic_AlwaysPanickingDeadLetters(t *testing.T) {
	store := events.NewInMemoryDedupeStore(10, time.Hour)
	h := &panicky{panicFor: 1000}
	sub := events.Subscription{
		Handler:  events.Dedupe(store)(h.handle),
		MaxRetry: 2,
		Backoff:  noBackoff,
		DLQ:      "x.dlq",
	}
	pub := &capturePub{}

	events.DeliverWithRetry(context.Background(), pub, sub,
		events.Event{ID: "panic-always", Type: "x", Time: time.Now()})

	if n := h.count(); n != 3 {
		t.Errorf("handler ran %d time(s), want 3 (MaxRetry=2 → 3 attempts)", n)
	}
	if got := pub.published(); len(got) != 1 || got[0].Type != "x.dlq" {
		t.Fatalf("published %v, want exactly one x.dlq dead-letter", got)
	}
}

// The SQL store's Release is a different statement from the in-memory delete.
func TestDedupePanic_SQLStoreReleasesOnPanic(t *testing.T) {
	db := openDedupeDB(t)
	store := events.NewSQLDedupeStore(db, "sqlite")
	h := &panicky{panicFor: 1}
	sub := events.Subscription{
		Handler:  events.Dedupe(store)(h.handle),
		MaxRetry: 3,
		Backoff:  noBackoff,
	}

	events.DeliverWithRetry(context.Background(), &capturePub{}, sub,
		events.Event{ID: "sql-panic", Type: "x", Time: time.Now()})

	if n := h.count(); n != 2 {
		t.Errorf("SQL store: handler ran %d time(s), want 2", n)
	}
}

// MUST STILL WORK: the panic still reaches deliverOnce's recovery, so OnPanic
// fires and the stack it receives names the handler that panicked — the
// release must not swallow the panic or re-raise it from a frame of its own.
func TestDedupePanic_OnPanicStillSeesTheHandlerStack(t *testing.T) {
	store := events.NewInMemoryDedupeStore(10, time.Hour)
	h := &panicky{panicFor: 1}
	var (
		mu     sync.Mutex
		stacks []string
	)
	sub := events.Subscription{
		Handler:  events.Dedupe(store)(h.handle),
		MaxRetry: 1,
		Backoff:  noBackoff,
		OnPanic: func(_ events.Event, _ any, stack []byte) {
			mu.Lock()
			stacks = append(stacks, string(stack))
			mu.Unlock()
		},
	}

	events.DeliverWithRetry(context.Background(), &capturePub{}, sub,
		events.Event{ID: "panic-stack", Type: "x", Time: time.Now()})

	mu.Lock()
	defer mu.Unlock()
	if len(stacks) != 1 {
		t.Fatalf("OnPanic called %d time(s), want 1", len(stacks))
	}
	if !strings.Contains(stacks[0], "(*panicky).handle") {
		t.Errorf("OnPanic stack does not reach the panicking handler:\n%s", stacks[0])
	}
}

// MUST STILL WORK: a handler that succeeds keeps its claim, so a genuine
// redelivery is still dropped. A release that ran unconditionally from the
// defer would pass every test above and defeat the store.
func TestDedupePanic_SuccessKeepsTheClaim(t *testing.T) {
	store := events.NewInMemoryDedupeStore(10, time.Hour)
	h := &panicky{panicFor: 0}
	sub := events.Subscription{
		Handler:  events.Dedupe(store)(h.handle),
		MaxRetry: 3,
		Backoff:  noBackoff,
	}
	e := events.Event{ID: "ok-once", Type: "x", Time: time.Now()}

	events.DeliverWithRetry(context.Background(), &capturePub{}, sub, e)
	events.DeliverWithRetry(context.Background(), &capturePub{}, sub, e)

	if n := h.count(); n != 1 {
		t.Errorf("handler ran %d time(s), want 1: a processed event was not deduplicated", n)
	}
}

package events

// Audit EVT-2: there was no way for a handler to say "retrying cannot fix
// this". events.Webhook papered over that by returning nil for every 4xx, which
// acknowledged the event as delivered. ErrPermanent is the missing signal:
// DeliverWithRetry skips the attempts it has left and dead-letters (or drops)
// at once.
//
//	go test ./events/ -run TestDeliverWithRetry_Permanent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

// A permanent failure is attempted once and dead-lettered, however many
// retries the subscription allows.
func TestDeliverWithRetry_PermanentSkipsRetriesAndDeadLetters(t *testing.T) {
	var calls atomic.Int32
	pub := &recordingPublisher{}
	sub := Subscription{
		MaxRetry: 5,
		DLQ:      "widget.dlq",
		Handler: func(context.Context, Event) error {
			calls.Add(1)
			return fmt.Errorf("%w: unknown widget", ErrPermanent)
		},
	}

	settled := DeliverWithRetry(context.Background(), pub, sub, Event{ID: "p1", Type: "widget.created"})

	if n := calls.Load(); n != 1 {
		t.Errorf("handler ran %d time(s), want 1: a permanent failure must not be retried", n)
	}
	if !settled {
		t.Error("a dead-lettered permanent failure reported unsettled")
	}
	if len(pub.published) != 1 || pub.published[0].Type != "widget.dlq" {
		t.Fatalf("published %v, want one widget.dlq dead-letter", pub.published)
	}
}

// With no DLQ a permanent failure is the same bounded drop as exhaustion:
// settled, so the broker does not redeliver it for ever.
func TestDeliverWithRetry_PermanentWithoutDLQIsSettled(t *testing.T) {
	var calls atomic.Int32
	sub := Subscription{
		MaxRetry: 3,
		Handler: func(context.Context, Event) error {
			calls.Add(1)
			return fmt.Errorf("wrapped twice: %w", fmt.Errorf("%w: bad", ErrPermanent))
		},
	}

	if !DeliverWithRetry(context.Background(), &recordingPublisher{}, sub, Event{ID: "p2"}) {
		t.Error("permanent failure with no DLQ reported unsettled")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("handler ran %d time(s), want 1 (errors.Is must see through wrapping)", n)
	}
}

// The dead-letter log reports the attempts actually made, not MaxRetry+1.
func TestDeliverWithRetry_PermanentLogsTheRealAttemptCount(t *testing.T) {
	logs := captureLogs(t)
	sub := Subscription{
		MaxRetry: 4,
		DLQ:      "widget.dlq",
		Handler:  func(context.Context, Event) error { return ErrPermanent },
	}
	DeliverWithRetry(context.Background(), &recordingPublisher{}, sub, Event{ID: "p3"})

	var recs []capturedLog
	for _, l := range *logs {
		if l.msg == "events: handler failed permanently, dead-lettering" {
			recs = append(recs, l)
		}
	}
	if len(recs) != 1 {
		t.Fatalf("want one permanent dead-letter ERROR, got %d; all: %v", len(recs), *logs)
	}
	if got := recs[0].attrs["attempts"]; got != int64(1) {
		t.Errorf("attempts = %v, want 1", got)
	}
}

// MUST STILL WORK: an ordinary error still uses every attempt.
func TestDeliverWithRetry_OrdinaryErrorStillRetries(t *testing.T) {
	var calls atomic.Int32
	sub := Subscription{
		MaxRetry: 2,
		Handler: func(context.Context, Event) error {
			calls.Add(1)
			return errors.New("transient")
		},
	}
	DeliverWithRetry(context.Background(), &recordingPublisher{}, sub, Event{ID: "p4"})
	if n := calls.Load(); n != 3 {
		t.Errorf("handler ran %d time(s), want 3 (MaxRetry=2)", n)
	}
}

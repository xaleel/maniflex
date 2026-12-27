package redis

// Audit JOB-13: failures that stop jobs from running, but were discarded, so the
// queue only looked idle.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/xaleel/maniflex/jobs"
)

// captureLog collects what the package logs during the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// A missing group is created, so jobs flow again — including those enqueued
// before it was.
func TestServer_MissingGroupIsCreated(t *testing.T) {
	log := captureLog(t)
	ctx := context.Background()
	q, client := serverQueue(t, Options{})
	if err := client.Del(ctx, q.stream).Err(); err != nil { // the group goes with it
		t.Fatal(err)
	}
	if _, err := q.Enqueue(ctx, jobs.Job{ID: "j", Type: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := dequeueOne(t, q); got.ID != "j" {
		t.Errorf("dequeued %q, want j", got.ID)
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), "group") {
		t.Errorf("logged %q, want one WARN about the group", log)
	}
}

// If it cannot be created, the Worker must hear about it.
func TestSilent_GroupThatCannotBeCreatedIsAnError(t *testing.T) {
	ops := newFakeOps()
	ops.readErr = errors.New("NOGROUP No such key")
	ops.ensureErr = errors.New("NOPERM no permission")
	q := queueWith(ops, time.Minute)
	if _, err := q.Dequeue(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Errorf("Dequeue = %v, want the reason", err)
	}
}

// These run on every tick or poll, so they are logged, but not each time.
func TestSilent_BackgroundFailuresAreLoggedOnceInAWhile(t *testing.T) {
	ctx := context.Background()
	t.Run("promote", func(t *testing.T) {
		log := captureLog(t)
		f := newFakePromoter()
		f.err = errors.New("NOPERM eval")
		q := queueForPromote(f)
		for range 3 {
			q.promoteDue(ctx)
		}
		if n := strings.Count(log.String(), "NOPERM eval"); n != 1 {
			t.Errorf("logged %d times, want 1: %s", n, log)
		}
	})
	t.Run("reclaim", func(t *testing.T) {
		log := captureLog(t)
		ops := newFakeOps()
		ops.claimErr = errors.New("NOPERM xautoclaim")
		q := queueWith(ops, time.Minute)
		for range 3 {
			if _, err := q.Dequeue(ctx, 1); err != nil {
				t.Errorf("a failed reclaim must not stop new jobs: %v", err)
			}
		}
		if n := strings.Count(log.String(), "NOPERM xautoclaim"); n != 1 {
			t.Errorf("logged %d times, want 1: %s", n, log)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		log := captureLog(t)
		f := newFakePromoter()
		f.err = context.Canceled
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		queueForPromote(f).promoteDue(stopped)
		if log.Len() != 0 {
			t.Errorf("a shutdown was logged as a failure: %s", log)
		}
	})
}

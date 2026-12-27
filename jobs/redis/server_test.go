package redis

// The job queue against a real Redis, for what the fakes cannot show: the
// scripts, the pending list, and what is left in Redis afterwards. Skipped
// unless MANIFLEX_TEST_REDIS_ADDR names a server:
//
//	MANIFLEX_TEST_REDIS_ADDR=127.0.0.1:6379 go test ./jobs/redis/ -run TestServer

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/xaleel/maniflex/jobs"
)

// serverQueue returns a queue on a stream of its own, removed afterwards.
func serverQueue(t *testing.T, opts Options) (*Queue, *goredis.Client) {
	t.Helper()
	addr := os.Getenv("MANIFLEX_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set MANIFLEX_TEST_REDIS_ADDR to a Redis server to run")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	if opts.Stream == "" {
		opts.Stream = fmt.Sprintf("mfxtest:%s:%d", strings.ToLower(t.Name()), time.Now().UnixNano())
	}
	stream := opts.Stream
	t.Cleanup(func() {
		client.Del(context.Background(), stream, stream+delayedSetSuffix, stream+":dead")
		client.Close()
	})
	q := New(client, opts)
	if err := q.EnsureGroup(context.Background()); err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	return q, client
}

func dequeueOne(t *testing.T, q *Queue) jobs.Job {
	t.Helper()
	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("dequeued %d jobs, want 1", len(got))
	}
	return got[0]
}

// ── JOB-2: Backoff, and entries that will not decode ──────────────────────────

// A job with a Backoff was accepted, then dropped at its first delivery: the
// policy is an interface, which JSON can write but not read back.
func TestServer_BackoffSurvivesTheQueue(t *testing.T) {
	exp := jobs.ExponentialBackoff{Base: time.Minute, Max: time.Hour}
	for name, tc := range map[string]struct{ in, want jobs.BackoffPolicy }{
		"fixed":       {jobs.FixedBackoff{Delay: 7 * time.Second}, jobs.FixedBackoff{Delay: 7 * time.Second}},
		"fixed zero":  {jobs.FixedBackoff{}, jobs.FixedBackoff{}},
		"exponential": {exp, exp},
		"pointer":     {&exp, exp},
		"none":        {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			q, _ := serverQueue(t, Options{})
			if _, err := q.Enqueue(context.Background(), jobs.Job{Type: "t", Backoff: tc.in}); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			if got := dequeueOne(t, q); got.Backoff != tc.want {
				t.Errorf("Backoff = %#v, want %#v", got.Backoff, tc.want)
			}
		})
	}
}

// customBackoff is a policy the queue has no way to rebuild in another process.
type customBackoff struct{ Step time.Duration }

func (c customBackoff) Next(int) time.Duration { return c.Step }

// It is refused where the caller can see it, and a batch holding one enqueues
// nothing.
func TestServer_CustomBackoffIsRefused(t *testing.T) {
	q, client := serverQueue(t, Options{})
	ctx := context.Background()
	bad := jobs.Job{Type: "t", Backoff: customBackoff{time.Second}}
	if _, err := q.Enqueue(ctx, bad); err == nil || !strings.Contains(err.Error(), "customBackoff") {
		t.Errorf("Enqueue = %v, want an error naming the policy", err)
	}
	if _, err := q.EnqueueBatch(ctx, []jobs.Job{{Type: "t"}, bad}); err == nil {
		t.Error("EnqueueBatch accepted a policy it cannot store")
	}
	if n := client.XLen(ctx, q.stream).Val(); n != 0 {
		t.Errorf("%d jobs were enqueued, want none", n)
	}
}

// An entry that will not decode is moved aside with the reason, not deleted.
func TestServer_UndecodableEntryIsKeptOnTheDeadStream(t *testing.T) {
	q, client := serverQueue(t, Options{})
	ctx := context.Background()
	for _, values := range []map[string]any{{"job": "{not json"}, {"something": "else"}} {
		if err := client.XAdd(ctx, &goredis.XAddArgs{Stream: q.stream, Values: values}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.Enqueue(ctx, jobs.Job{ID: "good", Type: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := dequeueOne(t, q); got.ID != "good" {
		t.Errorf("dequeued %q, want the decodable job", got.ID)
	}
	dead, err := client.XRange(ctx, q.stream+":dead", "-", "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(dead) != 2 || dead[0].Values["job"] != "{not json" || dead[0].Values["error"] == "" {
		t.Errorf("dead stream holds %v, want both entries, the first with its bytes and an error", dead)
	}
	if p := client.XPending(ctx, q.stream, q.group).Val(); p.Count != 1 {
		t.Errorf("%d entries pending, want only the good job", p.Count)
	}
}

// ── JOB-3: a job that kills its worker ────────────────────────────────────────

// Every delivery that ends in a crash has to count, or a job that kills its
// worker is handed out for ever. The stored entry never changes, so the count
// comes from Redis' own record of deliveries.
func TestServer_CrashedDeliveriesSpendTheRetryBudget(t *testing.T) {
	ctx := context.Background()
	first, client := serverQueue(t, Options{ConsumerID: "w0"})
	if _, err := first.Enqueue(ctx, jobs.Job{ID: "killer", Type: "t", MaxRetry: 3}); err != nil {
		t.Fatal(err)
	}
	if j := dequeueOne(t, first); j.Attempts != 1 {
		t.Fatalf("first delivery: Attempts = %d, want 1", j.Attempts)
	}
	// Renewing is what a live worker does; it must not look like a delivery.
	for range 5 {
		if err := first.RenewLease(ctx, "killer", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	// Each crash is a worker that never acks; the next one is a new process.
	for want := 2; want <= 3; want++ {
		time.Sleep(5 * time.Millisecond)
		w := New(client, Options{Stream: first.stream, ConsumerID: fmt.Sprint("w", want), ReclaimMinIdle: time.Millisecond})
		if j := dequeueOne(t, w); j.Attempts != want {
			t.Fatalf("Attempts = %d after %d crashes, want %d", j.Attempts, want-1, want)
		}
	}
	time.Sleep(5 * time.Millisecond)
	w := New(client, Options{Stream: first.stream, ConsumerID: "last", ReclaimMinIdle: time.Millisecond})
	if got, err := w.Dequeue(ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("dequeued %+v (err %v), want the job dead-lettered: its 3 attempts are spent", got, err)
	}
	dead := client.XRange(ctx, first.stream+":dead", "-", "+").Val()
	if len(dead) != 1 || !strings.Contains(fmt.Sprint(dead[0].Values["job"]), "killer") {
		t.Errorf("dead stream holds %v, want the job", dead)
	}
	if p := client.XPending(ctx, first.stream, first.group).Val(); p.Count != 0 {
		t.Errorf("%d entries still pending, want 0", p.Count)
	}
}

// Attempts spent before a retry and deliveries lost since then add up.
func TestServer_CrashAfterARetryAddsToTheAttemptsAlreadySpent(t *testing.T) {
	ctx := context.Background()
	q, client := serverQueue(t, Options{ConsumerID: "w0"})
	if _, err := q.Enqueue(ctx, jobs.Job{ID: "j", Type: "t", MaxRetry: 5}); err != nil {
		t.Fatal(err)
	}
	if err := q.Nack(ctx, dequeueOne(t, q).ID, nil, 0); err != nil {
		t.Fatal(err)
	}
	if j := dequeueOne(t, q); j.Attempts != 2 {
		t.Fatalf("Attempts = %d after a Nack, want 2", j.Attempts)
	}
	time.Sleep(5 * time.Millisecond)
	w := New(client, Options{Stream: q.stream, ConsumerID: "w1", ReclaimMinIdle: time.Millisecond})
	if j := dequeueOne(t, w); j.Attempts != 3 {
		t.Errorf("Attempts = %d after a Nack and a crash, want 3", j.Attempts)
	}
}

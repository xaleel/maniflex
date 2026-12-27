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

// ── JOB-4: Nack and Requeue must not lose the job ─────────────────────────────

// giveBack is each way the worker returns a job to the queue.
var giveBack = map[string]func(*Queue, jobs.Job, time.Duration) error{
	"Nack": func(q *Queue, j jobs.Job, d time.Duration) error {
		return q.Nack(context.Background(), j.ID, nil, d)
	},
	"Requeue": func(q *Queue, j jobs.Job, d time.Duration) error {
		return q.Requeue(context.Background(), j, d)
	},
}

// When the job cannot be put back, its pending entry is the only copy left and
// must stay for another worker to reclaim. It used to be acked first.
func TestServer_FailedReturnKeepsTheJob(t *testing.T) {
	for name, back := range giveBack {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			q, client := serverQueue(t, Options{})
			if _, err := q.Enqueue(ctx, jobs.Job{ID: "j", Type: "t"}); err != nil {
				t.Fatal(err)
			}
			j := dequeueOne(t, q)
			// A key of the wrong type makes Redis refuse the delayed write.
			if err := client.Set(ctx, q.delayed, "not a sorted set", 0).Err(); err != nil {
				t.Fatal(err)
			}
			if err := back(q, j, time.Hour); err == nil {
				t.Fatal("no error although the job could not be put back")
			}
			if p := client.XPending(ctx, q.stream, q.group).Val(); p.Count != 1 {
				t.Fatalf("%d entries pending, want 1: the job is gone", p.Count)
			}
			time.Sleep(5 * time.Millisecond)
			w := New(client, Options{Stream: q.stream, ConsumerID: "other", ReclaimMinIdle: time.Millisecond})
			if got := dequeueOne(t, w); got.ID != "j" {
				t.Errorf("reclaimed %q, want j", got.ID)
			}
		})
	}
}

// The other half: once put back there is exactly one copy, not two.
func TestServer_ReturnedJobExistsOnce(t *testing.T) {
	for name, back := range giveBack {
		for _, delay := range []time.Duration{0, time.Hour} {
			t.Run(fmt.Sprint(name, delay), func(t *testing.T) {
				ctx := context.Background()
				q, client := serverQueue(t, Options{})
				if _, err := q.Enqueue(ctx, jobs.Job{ID: "j", Type: "t"}); err != nil {
					t.Fatal(err)
				}
				if err := back(q, dequeueOne(t, q), delay); err != nil {
					t.Fatal(err)
				}
				if p := client.XPending(ctx, q.stream, q.group).Val(); p.Count != 0 {
					t.Errorf("%d entries pending, want 0: it would be reclaimed as well", p.Count)
				}
				delayed := client.ZCard(ctx, q.delayed).Val()
				got, err := q.Dequeue(ctx, 10)
				if err != nil {
					t.Fatal(err)
				}
				wantNow, wantDelayed := 1, int64(0)
				if delay > 0 {
					wantNow, wantDelayed = 0, 1
				}
				if len(got) != wantNow || delayed != wantDelayed {
					t.Errorf("%d ready and %d delayed, want %d and %d", len(got), delayed, wantNow, wantDelayed)
				}
			})
		}
	}
}

// A worker that stalled past the window no longer owns the job. Putting it back
// then would add a second copy beside the one the new owner is running.
func TestServer_StaleWorkerDoesNotPutTheJobBack(t *testing.T) {
	for name, back := range giveBack {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			stale, client := serverQueue(t, Options{ConsumerID: "stale"})
			if _, err := stale.Enqueue(ctx, jobs.Job{ID: "j", Type: "t"}); err != nil {
				t.Fatal(err)
			}
			j := dequeueOne(t, stale)
			time.Sleep(5 * time.Millisecond)
			owner := New(client, Options{Stream: stale.stream, ConsumerID: "owner", ReclaimMinIdle: time.Millisecond})
			dequeueOne(t, owner)
			if err := back(stale, j, 0); err == nil {
				t.Error("no error although another worker owns the job")
			}
			if n := client.XLen(ctx, stale.stream).Val(); n != 1 {
				t.Errorf("stream holds %d entries, want 1: a second copy was added", n)
			}
			if p := client.XPending(ctx, stale.stream, stale.group).Val(); p.Consumers["owner"] != 1 {
				t.Errorf("pending = %v, want the job still held by its owner", p.Consumers)
			}
		})
	}
}

// ── JOB-9: MaxLen ─────────────────────────────────────────────────────────────

// Trimming keeps the last MaxLen entries but takes finished ones only: a job that
// is waiting or running is kept however long the stream gets, for every group
// reading it.
func TestServer_MaxLenTrimsOnlyFinishedJobs(t *testing.T) {
	ctx := context.Background()
	q, client := serverQueue(t, Options{MaxLen: 5})
	enqueue := func(n int) {
		for range n {
			if _, err := q.Enqueue(ctx, jobs.Job{Type: "t"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	trim := func(want int64, why string) {
		t.Helper()
		if err := q.trim(ctx); err != nil {
			t.Fatal(err)
		}
		if n := client.XLen(ctx, q.stream).Val(); n != want {
			t.Fatalf("%d entries after trimming, want %d: %s", n, want, why)
		}
	}
	take := func(n int) (out []jobs.Job) {
		for len(out) < n {
			got, err := q.Dequeue(ctx, n-len(out))
			if err != nil || len(got) == 0 {
				t.Fatalf("dequeue: %d jobs, %v", len(got), err)
			}
			out = append(out, got...)
		}
		return out
	}
	ack := func(js []jobs.Job) {
		for _, j := range js {
			if err := q.Ack(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	enqueue(20)
	trim(20, "none has been delivered")
	js := take(10)
	trim(20, "the delivered ones are still running")
	ack(js[1:])
	trim(20, "the oldest is still running")
	ack(js[:1])
	trim(11, "the 10 waiting must stay, and the last finished one marks how far the group has read")
	ack(take(10))
	trim(5, "all are finished")

	// A second group that has read nothing still needs every entry. Its name puts
	// it last in the listing, so trimming has to look past the first group.
	if err := client.XGroupCreate(ctx, q.stream, "zz-audit", "0").Err(); err != nil {
		t.Fatal(err)
	}
	enqueue(3)
	ack(take(3))
	trim(8, "another group has not read them")
}

// A backlog larger than one step is worked off in one call.
func TestServer_MaxLenTrimsABacklog(t *testing.T) {
	ctx := context.Background()
	q, client := serverQueue(t, Options{MaxLen: 10})
	pipe := client.Pipeline()
	for range 2500 {
		pipe.XAdd(ctx, &goredis.XAddArgs{Stream: q.stream, Values: map[string]any{"job": `{"ID":"x","Type":"t"}`}})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.XGroupSetID(ctx, q.stream, q.group, "$").Err(); err != nil {
		t.Fatal(err)
	}
	if err := q.trim(ctx); err != nil {
		t.Fatal(err)
	}
	if n := client.XLen(ctx, q.stream).Val(); n != 10 {
		t.Errorf("%d entries left, want 10", n)
	}
}

// The worker's own polling applies it; without MaxLen nothing is removed.
func TestServer_DequeueTrimsOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	for maxLen, want := range map[int64]int64{0: 6, 2: 2} {
		q, client := serverQueue(t, Options{MaxLen: maxLen})
		for range 6 {
			if _, err := q.Enqueue(ctx, jobs.Job{Type: "t"}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := New(client, Options{Stream: q.stream, ConsumerID: q.consumerID}).Dequeue(ctx, 6)
		if err != nil || len(got) != 6 {
			t.Fatalf("dequeued %d, %v", len(got), err)
		}
		if err := client.XAck(ctx, q.stream, q.group, ackIDs(t, client, q)...).Err(); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Dequeue(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if n := client.XLen(ctx, q.stream).Val(); n != want {
			t.Errorf("MaxLen %d: %d entries left, want %d", maxLen, n, want)
		}
	}
}

func ackIDs(t *testing.T, client *goredis.Client, q *Queue) (ids []string) {
	t.Helper()
	p, err := client.XPendingExt(context.Background(), &goredis.XPendingExtArgs{
		Stream: q.stream, Group: q.group, Start: "-", End: "+", Count: 100}).Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p {
		ids = append(ids, e.ID)
	}
	return ids
}

// A worker whose job went quiet for ReclaimMinIdle can reclaim it itself, with the
// first run still going. The message, the consumer and the job id are then the same
// for both runs, and only the attempt tells them apart.
func TestServer_OldRunCannotEndTheNewOneOnTheSameWorker(t *testing.T) {
	ctx := context.Background()
	q, client := serverQueue(t, Options{ReclaimMinIdle: 20 * time.Millisecond, ConsumerID: "w"})
	if _, err := q.Enqueue(ctx, jobs.Job{ID: "j", Type: "t", MaxRetry: 9}); err != nil {
		t.Fatal(err)
	}
	first := dequeueOne(t, q)
	time.Sleep(40 * time.Millisecond)
	second := dequeueOne(t, q)
	if first.Attempts != 1 || second.Attempts != 2 {
		t.Fatalf("attempts %d and %d, want 1 and 2", first.Attempts, second.Attempts)
	}
	entries := func() (stream, pending int64) {
		p, err := client.XPending(ctx, q.stream, q.group).Result()
		if err != nil {
			t.Fatal(err)
		}
		return client.XLen(ctx, q.stream).Val() + client.ZCard(ctx, q.delayed).Val(), p.Count
	}
	old, live := jobs.WithAttempt(ctx, 1), jobs.WithAttempt(ctx, 2)
	calls := []struct {
		name string
		call func() error
	}{
		{"RenewLease", func() error { return q.RenewLease(old, "j", 0) }},
		{"Requeue", func() error { return q.Requeue(old, first, 0) }},
		{"Nack", func() error { return q.Nack(old, "j", nil, 0) }},
		{"Dead", func() error { return q.Dead(old, "j", nil) }},
		{"Ack", func() error { return q.Ack(old, "j") }},
	}
	for _, c := range calls {
		if c.call() == nil {
			t.Errorf("%s by the old run reported success", c.name)
		}
		if s, p := entries(); s != 1 || p != 1 {
			t.Errorf("after %s by the old run: %d entries, %d pending, want 1 and 1", c.name, s, p)
		}
	}
	if err := q.Ack(live, "j"); err != nil {
		t.Errorf("Ack by the live run: %v", err)
	}
	if s, p := entries(); s != 1 || p != 0 {
		t.Errorf("after the live run's Ack: %d entries, %d pending, want 1 and 0", s, p)
	}
	// The old run ending last must not store the finished job again either.
	if q.Requeue(old, first, 0) == nil {
		t.Error("Requeue of a finished job by the old run reported success")
	}
	if s, _ := entries(); s != 1 {
		t.Errorf("%d entries, want 1: the finished job was queued again", s)
	}
}

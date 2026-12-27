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

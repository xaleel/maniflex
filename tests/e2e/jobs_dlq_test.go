package e2e

// Audit JOB-7: a dead-letter job whose own handler kept failing was dead-lettered
// into another dead-letter job, wrapping the last one, for as long as the handler
// was broken.
//
//	go test ./e2e/ -run TestJobsDLQ

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/jobs"
	"github.com/xaleel/maniflex/jobs/inproc"
)

// dlqQueue is an in-process queue that records what is enqueued on it.
type dlqQueue struct {
	*inproc.Queue
	mu  sync.Mutex
	got []jobs.Job
}

func (q *dlqQueue) Enqueue(ctx context.Context, j jobs.Job) (string, error) {
	q.mu.Lock()
	q.got = append(q.got, j)
	q.mu.Unlock()
	return q.Queue.Enqueue(ctx, j)
}

func (q *dlqQueue) enqueued() []jobs.Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]jobs.Job(nil), q.got...)
}

func TestJobsDLQ_FailingHandlerDoesNotFeedItself(t *testing.T) {
	q := &dlqQueue{Queue: inproc.New()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	runs := map[string]int{}
	fail := func(_ context.Context, j jobs.Job) (jobs.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		runs[j.Type]++
		return jobs.Result{}, errors.New("webhook is down")
	}
	w, err := jobs.NewWorker(jobs.WorkerConfig{
		Source: q, DLQType: "dead", EmptyQueueBackoff: 5 * time.Millisecond, Concurrency: 1,
		Handlers: map[string]jobs.Handler{"work": fail, "dead": fail},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(ctx, jobs.Job{
		Type: "work", MaxRetry: 2, Backoff: jobs.FixedBackoff{}, Payload: json.RawMessage(`{"n":1}`),
		Headers: map[string]string{"k": "v", jobs.HeaderUnhandledRequeues: "7"},
	}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = w.Run(ctx) }()

	time.Sleep(400 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if runs["work"] != 2 || runs["dead"] != 2 {
		t.Errorf("runs = %v, want each job tried twice and then dropped", runs)
	}

	got := q.enqueued()
	if len(got) < 2 {
		t.Fatalf("%d jobs enqueued, want the job and its dead-letter job", len(got))
	}
	dlq := got[1]
	// Adapters store Attempts, so a carried-over count left the dead-letter job
	// no retries of its own.
	if dlq.Attempts != 0 {
		t.Errorf("the dead-letter job starts at attempt %d, want 0", dlq.Attempts)
	}
	if _, ok := dlq.Headers[jobs.HeaderUnhandledRequeues]; ok || dlq.Headers["k"] != "v" {
		t.Errorf("Headers = %v, want the job's own without the worker's counter", dlq.Headers)
	}
}

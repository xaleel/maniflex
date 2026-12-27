package e2e

// Audit JOB-6: stopping a worker cancelled its running handlers, and the
// cancellation was charged as a failed attempt. A deploy therefore spent a retry
// of every job in flight, and dead-lettered those on their last one with
// "context canceled". An interrupted job now goes back unspent, and Worker.Stop
// lets handlers finish instead of interrupting them.
//
//	go test ./e2e/ -run TestJobsStop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/jobs"
	"github.com/xaleel/maniflex/jobs/inproc"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
)

// stopSink records each job's transitions as "from>to".
type stopSink struct {
	mu  sync.Mutex
	got []string
}

func (s *stopSink) Transition(_ context.Context, _ string, from, to jobs.Status, _ jobs.StatusInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, fmt.Sprintf("%s>%s", from, to))
	return nil
}

func (s *stopSink) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprint(s.got)
}

// startStopWorker runs a one-slot worker on src. ran is closed when Run returns.
func startStopWorker(t *testing.T, src jobs.Source, sink jobs.StatusSink, h jobs.Handler) (w *jobs.Worker, cancel context.CancelFunc, ran chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w, err := jobs.NewWorker(jobs.WorkerConfig{
		Source: src, Status: sink, Concurrency: 1,
		EmptyQueueBackoff: 5 * time.Millisecond,
		Handlers:          map[string]jobs.Handler{"t": h},
	})
	if err != nil {
		t.Fatal(err)
	}
	ran = make(chan struct{})
	go func() { defer close(ran); _ = w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-ran })
	return w, cancel, ran
}

func within(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func shutdownOK(t *testing.T, w *jobs.Worker) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// A job on its only attempt, interrupted by a shutdown, must come back whole.
func TestJobsStop_InterruptedJobKeepsItsAttempt(t *testing.T) {
	ctx := context.Background()
	db := rawJobsDB(t)
	if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName("stop_jobs")); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]jobs.Queue{
		"sql":    jobssql.New(db, jobssql.WithTableName("stop_jobs")),
		"inproc": inproc.New(),
	} {
		t.Run(name, func(t *testing.T) {
			id, err := q.Enqueue(ctx, jobs.Job{Type: "t", MaxRetry: 1})
			if err != nil {
				t.Fatal(err)
			}
			started, sink := make(chan struct{}), &stopSink{}
			w, cancel, _ := startStopWorker(t, q.(jobs.Source), sink, func(ctx context.Context, _ jobs.Job) (jobs.Result, error) {
				close(started)
				<-ctx.Done()
				return jobs.Result{}, fmt.Errorf("calling the API: %w", ctx.Err())
			})
			within(t, "the handler", started)
			cancel()
			shutdownOK(t, w)

			st, err := q.(jobs.Inspector).Get(ctx, id)
			if err != nil || st.Status != jobs.StatusEnqueued {
				t.Fatalf("after shutdown the job is %q (err %v), want enqueued", st.Status, err)
			}
			if got, want := sink.all(), "[enqueued>running running>enqueued]"; got != want {
				t.Errorf("transitions = %s, want %s", got, want)
			}
			// It waits a moment before it can be claimed; then it is attempt 1 again.
			deadline := time.Now().Add(5 * time.Second)
			for {
				got, err := q.(jobs.Source).Dequeue(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) == 1 {
					if got[0].Attempts != 1 {
						t.Errorf("redelivered on attempt %d, want 1", got[0].Attempts)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("the job was never redelivered")
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// Only the shutdown's own cancellation is free. A handler that reports one while
// the worker runs normally — its own timeout, say — has failed.
func TestJobsStop_OnlyTheShutdownsCancellationIsFree(t *testing.T) {
	for name, tc := range map[string]struct {
		shutdown bool
		err      error
	}{
		"cancellation without a shutdown": {false, context.Canceled},
		"another error during a shutdown": {true, errors.New("card declined")},
	} {
		t.Run(name, func(t *testing.T) {
			q, sink := inproc.New(), &stopSink{}
			if _, err := q.Enqueue(context.Background(), jobs.Job{Type: "t", MaxRetry: 1}); err != nil {
				t.Fatal(err)
			}
			release, returned := make(chan struct{}), make(chan struct{})
			w, cancel, _ := startStopWorker(t, q, sink, func(context.Context, jobs.Job) (jobs.Result, error) {
				defer close(returned)
				<-release
				return jobs.Result{}, tc.err
			})
			if tc.shutdown {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}
			close(release)
			within(t, "the handler", returned)
			w.Stop()
			shutdownOK(t, w)
			if got, want := sink.all(), "[enqueued>running running>dead]"; got != want {
				t.Errorf("transitions = %s, want %s", got, want)
			}
		})
	}
}

// Stop: the running handler finishes with a live context, and nothing new starts.
func TestJobsStop_StopLetsRunningJobsFinish(t *testing.T) {
	ctx := context.Background()
	q := inproc.New()
	for range 2 {
		if _, err := q.Enqueue(ctx, jobs.Job{Type: "t", MaxRetry: 1}); err != nil {
			t.Fatal(err)
		}
	}
	started, release := make(chan struct{}, 2), make(chan struct{})
	sink := &stopSink{}
	w, _, ran := startStopWorker(t, q, sink, func(ctx context.Context, _ jobs.Job) (jobs.Result, error) {
		started <- struct{}{}
		<-release
		return jobs.Result{}, ctx.Err()
	})
	within(t, "the handler", started)
	w.Stop()
	w.Stop() // a second call is harmless
	within(t, "Run to return", ran)

	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := w.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v while a handler runs, want a timeout", err)
	}
	close(release)
	shutdownOK(t, w)

	if got, want := sink.all(), "[enqueued>running running>succeeded]"; got != want {
		t.Errorf("transitions = %s, want one job run to success: %s", got, want)
	}
	if left, err := q.Dequeue(ctx, 5); err != nil || len(left) != 1 {
		t.Errorf("%d jobs left in the queue (err %v), want the one not started", len(left), err)
	}
}

// An idle worker is asleep in one of two places; Stop must wake both.
func TestJobsStop_StopWakesAnIdleWorker(t *testing.T) {
	h := func(context.Context, jobs.Job) (jobs.Result, error) { return jobs.Result{}, nil }
	for name, src := range map[string]jobs.Source{
		"blocking source": inproc.New(),
		"polling source":  struct{ jobs.Source }{inproc.New()},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := jobs.NewWorker(jobs.WorkerConfig{
				Source: src, EmptyQueueBackoff: time.Minute, Handlers: map[string]jobs.Handler{"t": h},
			})
			if err != nil {
				t.Fatal(err)
			}
			ran := make(chan struct{})
			go func() { defer close(ran); _ = w.Run(context.Background()) }()
			time.Sleep(30 * time.Millisecond)
			w.Stop()
			within(t, "Run to return", ran)
		})
	}
}

// slowClaim hands over its one job only after release, as a claim that is on its
// way back from the database when the worker is told to stop.
type slowClaim struct {
	shutdownSource
	asked, release chan struct{}
}

func (s *slowClaim) Dequeue(ctx context.Context, n int) ([]jobs.Job, error) {
	close(s.asked)
	<-s.release
	return s.shutdownSource.Dequeue(ctx, n)
}

// Shutdown used to see no handler running and return, and the job claimed a
// moment later was cut off by the process exiting.
func TestJobsStop_ShutdownWaitsForAClaimInFlight(t *testing.T) {
	for _, how := range []string{"Stop", "cancel"} {
		t.Run(how, func(t *testing.T) {
			src := &slowClaim{asked: make(chan struct{}), release: make(chan struct{})}
			src.jobType, src.maxRetry, src.deliverAttempts, src.settled = "t", 3, 1, make(chan struct{})
			w, cancel, _ := startStopWorker(t, src, nil, func(context.Context, jobs.Job) (jobs.Result, error) {
				time.Sleep(20 * time.Millisecond)
				return jobs.Result{}, nil
			})
			within(t, "the claim", src.asked)
			if how == "Stop" {
				w.Stop()
			} else {
				cancel()
			}
			time.AfterFunc(20*time.Millisecond, func() { close(src.release) })
			shutdownOK(t, w)
			src.mu.Lock()
			defer src.mu.Unlock()
			if !src.ackCalled {
				t.Error("Shutdown returned before the claimed job had finished")
			}
		})
	}
}

package e2e

// Audit JOB-5: a worker whose lease lapsed could still finalise a job another
// worker had reclaimed, because Ack, Nack, Dead and Requeue matched on the id
// alone. The new owner's row was overwritten while it was running, so the job
// became claimable a third time and its GroupKey stopped excluding anything.
//
//	go test ./e2e/ -run TestJobsSQLFence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/xaleel/maniflex/jobs"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
)

func TestJobsSQLFence_StaleWorkerCannotTouchTheNewOwnersJob(t *testing.T) {
	ctx := context.Background()
	for i, tc := range []struct {
		name  string
		write func(*jobssql.Queue, jobs.Job) error
		// final marks the calls that end the owner's hold on the job.
		final bool
	}{
		{"Ack", func(q *jobssql.Queue, j jobs.Job) error { return q.Ack(ctx, j.ID) }, true},
		{"Nack", func(q *jobssql.Queue, j jobs.Job) error { return q.Nack(ctx, j.ID, errors.New("x"), 0) }, true},
		{"Dead", func(q *jobssql.Queue, j jobs.Job) error { return q.Dead(ctx, j.ID, errors.New("x")) }, true},
		{"Requeue", func(q *jobssql.Queue, j jobs.Job) error { return q.Requeue(ctx, j, 0) }, true},
		{"RenewLease", func(q *jobssql.Queue, j jobs.Job) error { return q.RenewLease(ctx, j.ID, time.Hour) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawJobsDB(t)
			table := fmt.Sprintf("fence_jobs_%d", i)
			if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName(table)); err != nil {
				t.Fatal(err)
			}
			worker := func() *jobssql.Queue { return jobssql.New(db, jobssql.WithTableName(table)) }

			stale, owner := worker(), worker()
			for range 2 { // the second job shows whether the key still excludes
				if _, err := stale.Enqueue(ctx, jobs.Job{Type: "t", GroupKey: "k", MaxRetry: 9}); err != nil {
					t.Fatal(err)
				}
			}
			held := claimJob(t, stale)
			if _, err := db.Exec(ph(`UPDATE `+table+` SET lease_until=? WHERE id=?`),
				time.Now().Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), held.ID); err != nil {
				t.Fatal(err)
			}
			got := claimJob(t, owner)
			if got.ID != held.ID || got.Attempts != 2 {
				t.Fatalf("owner claimed %s attempt %d, want the lapsed job on attempt 2", got.ID, got.Attempts)
			}
			lease, _ := leaseUntil(t, db, table, held.ID)

			if err := tc.write(stale, held); err == nil {
				t.Error("no error although another worker holds the job")
			}
			st, err := owner.Get(ctx, held.ID)
			if err != nil {
				t.Fatal(err)
			}
			if st.Status != jobs.StatusRunning || st.Attempts != 2 {
				t.Errorf("row is %s on attempt %d, want the owner's running attempt 2", st.Status, st.Attempts)
			}
			if now, _ := leaseUntil(t, db, table, held.ID); !now.Equal(lease) {
				t.Errorf("the owner's lease moved from %v to %v", lease, now)
			}
			if third, err := worker().Dequeue(ctx, 5); err != nil || len(third) != 0 {
				t.Errorf("a third worker claimed %v (err %v) while the key is held", third, err)
			}

			// The owner is unaffected, and its own claim is what counts.
			if err := tc.write(owner, got); err != nil {
				t.Errorf("the owner's own %s failed: %v", tc.name, err)
			}
			if st, _ := owner.Get(ctx, held.ID); tc.final && st.Status == jobs.StatusRunning {
				t.Errorf("the owner's %s did not take effect", tc.name)
			}
		})
	}
}

// The same worker can lose a job and then claim it back, with the first run still
// going. Both runs then belong to one Queue and share the job's id, so the Worker
// says which run it is finishing.
func TestJobsSQLFence_OldRunCannotEndTheNewOneOnTheSameWorker(t *testing.T) {
	for _, outcome := range []string{"succeeds", "fails", "dies"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			db := rawJobsDB(t)
			table := "refence_" + outcome
			if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName(table)); err != nil {
				t.Fatal(err)
			}
			q := jobssql.New(db, jobssql.WithTableName(table), jobssql.WithLeaseDuration(50*time.Millisecond))
			maxRetry := 9
			if outcome == "dies" {
				maxRetry = 2
			}
			id, err := q.Enqueue(ctx, jobs.Job{Type: "t", MaxRetry: maxRetry})
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan int, 4)
			release := map[int]chan struct{}{1: make(chan struct{}), 2: make(chan struct{})}
			w, err := jobs.NewWorker(jobs.WorkerConfig{
				Source: q, Concurrency: 2, EmptyQueueBackoff: 5 * time.Millisecond, MaxEmptyQueueBackoff: 5 * time.Millisecond,
				LeaseRenew: time.Hour, // the lease lapses under the first run
				Handlers: map[string]jobs.Handler{"t": func(_ context.Context, j jobs.Job) (jobs.Result, error) {
					started <- j.Attempts
					<-release[j.Attempts]
					if j.Attempts == 1 && outcome != "succeeds" {
						return jobs.Result{}, errors.New("x")
					}
					return jobs.Result{}, nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = w.Run(ctx) }()
			for want := 1; want <= 2; want++ {
				select {
				case got := <-started:
					if got != want {
						t.Fatalf("attempt %d started, want %d", got, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("attempt %d never started", want)
				}
			}
			w.Stop() // no third run: this is about the two that exist

			// Give the second run a lease that lasts, then let the first one end.
			if _, err := db.Exec(ph(`UPDATE `+table+` SET lease_until=? WHERE id=?`),
				time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), id); err != nil {
				t.Fatal(err)
			}
			close(release[1])
			time.Sleep(150 * time.Millisecond)
			if st, err := q.Get(ctx, id); err != nil || st.Status != jobs.StatusRunning || st.Attempts != 2 {
				t.Errorf("after the old run ended the job is %s on attempt %d (err %v), want running on 2", st.Status, st.Attempts, err)
			}
			close(release[2])
			shutdownOK(t, w)
			if st, err := q.Get(ctx, id); err != nil || st.Status != jobs.StatusSucceeded {
				t.Errorf("after the new run ended the job is %s (err %v), want succeeded", st.Status, err)
			}
		})
	}
}

// Each call the Worker makes about a job is refused for an attempt that is over,
// and refusing it leaves this Queue's own record of the live one alone.
func TestJobsSQLFence_EveryCallIsForOneAttempt(t *testing.T) {
	ctx := context.Background()
	db := rawJobsDB(t)
	const table = "refence_calls"
	if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName(table)); err != nil {
		t.Fatal(err)
	}
	q := jobssql.New(db, jobssql.WithTableName(table))
	id, err := q.Enqueue(ctx, jobs.Job{Type: "t", MaxRetry: 9})
	if err != nil {
		t.Fatal(err)
	}
	var j jobs.Job
	for range 2 {
		got, err := q.Dequeue(ctx, 1)
		if err != nil || len(got) != 1 {
			t.Fatalf("dequeue: %v, %d jobs", err, len(got))
		}
		if j = got[0]; j.Attempts == 1 {
			if _, err := db.Exec(ph(`UPDATE `+table+` SET status='enqueued', lease_until=NULL WHERE id=?`), id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if j.Attempts != 2 {
		t.Fatalf("on attempt %d, want 2", j.Attempts)
	}
	old := jobs.WithAttempt(ctx, 1)
	for name, call := range map[string]func() error{
		"Ack":        func() error { return q.Ack(old, id) },
		"Nack":       func() error { return q.Nack(old, id, errors.New("x"), 0) },
		"Dead":       func() error { return q.Dead(old, id, errors.New("x")) },
		"Requeue":    func() error { return q.Requeue(old, j, 0) },
		"RenewLease": func() error { return q.RenewLease(old, id, time.Hour) },
	} {
		if call() == nil {
			t.Errorf("%s for the attempt that is over reported success", name)
		}
		if st, err := q.Get(ctx, id); err != nil || st.Status != jobs.StatusRunning {
			t.Fatalf("after %s the job is %s (err %v), want running", name, st.Status, err)
		}
	}
	if _, err := db.Exec(ph(`UPDATE `+table+` SET attempts=3 WHERE id=?`), id); err != nil {
		t.Fatal(err)
	}
	if q.Ack(ctx, id) == nil {
		t.Error("a refused call made this Queue forget the claim it does hold")
	}
}

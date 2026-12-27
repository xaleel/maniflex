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

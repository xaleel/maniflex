package e2e

// Job.Backoff on jobs/sql (audit JOB-2). The row had nowhere to put it, so the
// documented per-job policy was accepted and silently replaced by the default.
//
//	go test ./e2e/ -run TestJobsBackoff

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xaleel/maniflex/jobs"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
)

func backoffQueue(t *testing.T, table string) *jobssql.Queue {
	t.Helper()
	db := rawJobsDB(t)
	if err := jobssql.Migrate(context.Background(), db, jobsDriver(), jobssql.WithTableName(table)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return jobssql.New(db, jobssql.WithTableName(table))
}

func claimJob(t *testing.T, q *jobssql.Queue) jobs.Job {
	t.Helper()
	got, err := q.Dequeue(context.Background(), 5)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("claimed %d jobs, want 1", len(got))
	}
	return got[0]
}

func TestJobsBackoff_SurvivesTheQueue(t *testing.T) {
	exp := jobs.ExponentialBackoff{Base: time.Minute, Max: time.Hour}
	for i, tc := range []struct{ in, want jobs.BackoffPolicy }{
		{jobs.FixedBackoff{Delay: 7 * time.Second}, jobs.FixedBackoff{Delay: 7 * time.Second}},
		{jobs.FixedBackoff{}, jobs.FixedBackoff{}},
		{exp, exp},
		{&exp, exp},
		{nil, nil},
	} {
		q := backoffQueue(t, "bo_jobs")
		ctx := context.Background()
		id, err := q.Enqueue(ctx, jobs.Job{Type: "t", Backoff: tc.in, Headers: map[string]string{"k": "v"}})
		if err != nil {
			t.Fatalf("case %d: enqueue: %v", i, err)
		}
		check := func(where string, j jobs.Job) {
			if j.Backoff != tc.want {
				t.Errorf("case %d, %s: Backoff = %#v, want %#v", i, where, j.Backoff, tc.want)
			}
			// However it is stored, the application's headers stay its own.
			if len(j.Headers) != 1 || j.Headers["k"] != "v" {
				t.Errorf("case %d, %s: Headers = %v, want only the job's own", i, where, j.Headers)
			}
		}
		j := claimJob(t, q)
		check("dequeue", j)
		st, err := q.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		check("inspector", st.Job)
		if err := q.Requeue(ctx, j, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		check("after requeue", claimJob(t, q))
	}
}

type customBackoff struct{ Step time.Duration }

func (c customBackoff) Next(int) time.Duration { return c.Step }

func TestJobsBackoff_CustomPolicyIsRefused(t *testing.T) {
	q := backoffQueue(t, "bo_custom_jobs")
	ctx := context.Background()
	bad := jobs.Job{Type: "t", Backoff: customBackoff{time.Second}}
	if _, err := q.Enqueue(ctx, bad); err == nil || !strings.Contains(err.Error(), "customBackoff") {
		t.Errorf("Enqueue = %v, want an error naming the policy", err)
	}
	if _, err := q.EnqueueBatch(ctx, []jobs.Job{{Type: "t"}, bad}); err == nil {
		t.Error("EnqueueBatch accepted a policy it cannot store")
	}
	if got, err := q.Dequeue(ctx, 5); err != nil || len(got) != 0 {
		t.Errorf("claimed %v (err %v), want nothing enqueued", got, err)
	}
}

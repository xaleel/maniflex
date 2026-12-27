package e2e

// Audit JOB-9: nothing removed a finished job, so job_queue and job_statuses grew
// for ever. Retention is opt-in, and only ever takes finished jobs.
//
//	go test ./e2e/ -run TestJobsRetention

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/jobs"
	"github.com/xaleel/maniflex/jobs/inproc"
	jobsmaniflex "github.com/xaleel/maniflex/jobs/maniflex"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

// oneOfEach leaves q holding a job in every status, with ids naming them.
func oneOfEach(t *testing.T, q *jobssql.Queue) {
	t.Helper()
	ctx := context.Background()
	for _, step := range []struct {
		id  string
		end func() error
	}{
		{"succeeded", func() error { return q.Ack(ctx, "succeeded") }},
		{"dead", func() error { return q.Dead(ctx, "dead", errors.New("x")) }},
		{"failed", func() error { return q.Nack(ctx, "failed", errors.New("x"), time.Hour) }},
		{"running", func() error { return nil }},
	} {
		if _, err := q.Enqueue(ctx, jobs.Job{ID: step.id, Type: "t"}); err != nil {
			t.Fatal(err)
		}
		claimJob(t, q)
		if err := step.end(); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"cancelled", "enqueued"} {
		if _, err := q.EnqueueAt(ctx, jobs.Job{ID: id, Type: "t"}, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Cancel(ctx, "cancelled"); err != nil {
		t.Fatal(err)
	}
}

func remaining(t *testing.T, q *jobssql.Queue) string {
	t.Helper()
	states, err := q.List(context.Background(), jobs.ListQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range states {
		ids = append(ids, s.ID)
	}
	sort.Strings(ids)
	return fmt.Sprint(ids)
}

const everyJob = "[cancelled dead enqueued failed running succeeded]"

func TestJobsRetention_SQLPrune(t *testing.T) {
	ctx := context.Background()
	q := backoffQueue(t, "prune_jobs")
	oneOfEach(t, q)
	if n, err := q.Prune(ctx, time.Hour); err != nil || n != 0 || remaining(t, q) != everyJob {
		t.Errorf("Prune(1h) = %d, %v leaving %s; want jobs newer than that kept", n, err, remaining(t, q))
	}
	time.Sleep(5 * time.Millisecond)
	n, err := q.Prune(ctx, time.Millisecond)
	if err != nil || n != 3 {
		t.Errorf("Prune = %d, %v; want the 3 finished jobs", n, err)
	}
	if got, want := remaining(t, q), "[enqueued failed running]"; got != want {
		t.Errorf("left %s, want %s", got, want)
	}
}

// Prune works in batches; it must not stop after the first.
func TestJobsRetention_SQLPruneTakesTheWholeBacklog(t *testing.T) {
	db := rawJobsDB(t)
	ctx := context.Background()
	if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName("prune_many")); err != nil {
		t.Fatal(err)
	}
	q := jobssql.New(db, jobssql.WithTableName("prune_many"))
	const total = 2500
	old := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	if _, err := db.Exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < %d)
		INSERT INTO prune_many (id,type,status,not_before,created_at,updated_at)
		SELECT 'j' || i, 't', 'succeeded', '%s', '%[2]s', '%[2]s' FROM n`, total, old)); err != nil {
		t.Fatal(err)
	}
	if n, err := q.Prune(ctx, time.Minute); err != nil || n != total {
		t.Errorf("Prune = %d, %v; want %d", n, err, total)
	}
}

// A worker applies WithRetention by itself, and keeps everything without it.
func TestJobsRetention_SQLOption(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		table string
		opts  []jobssql.Option
		want  string
	}{
		{"keep_all", nil, everyJob},
		{"keep_ms", []jobssql.Option{jobssql.WithRetention(time.Millisecond)}, "[enqueued failed running]"},
		{"keep_hour", []jobssql.Option{jobssql.WithRetention(time.Hour)}, everyJob},
	} {
		db := rawJobsDB(t)
		opts := append([]jobssql.Option{jobssql.WithTableName(tc.table)}, tc.opts...)
		if err := jobssql.Migrate(ctx, db, jobsDriver(), opts...); err != nil {
			t.Fatal(err)
		}
		oneOfEach(t, jobssql.New(db, jobssql.WithTableName(tc.table)))
		time.Sleep(5 * time.Millisecond)
		q := jobssql.New(db, opts...) // a worker starting on that table
		if _, err := q.Dequeue(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if got := remaining(t, q); got != tc.want {
			t.Errorf("%s: left %s, want %s", tc.table, got, tc.want)
		}
	}
}

func statusRows(t *testing.T, srv *testutil.Server) string {
	t.Helper()
	db := srv.ManiflexServer().DB()
	meta, _ := srv.ManiflexServer().Registry().Get("StatusModel")
	rows, _, err := db.FindMany(context.Background(), meta, &maniflex.QueryParams{Page: 1, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, fmt.Sprint(maniflex.RecordToMap(meta, r)["id"]))
	}
	sort.Strings(ids)
	return fmt.Sprint(ids)
}

func retentionServer(t *testing.T, opt jobsmaniflex.MountOptions) (*testutil.Server, jobs.StatusSink) {
	t.Helper()
	var sink jobs.StatusSink
	srv := testutil.NewServer(t, testutil.Options{
		Models: []any{testutil.User{}},
		Middleware: func(s *maniflex.Server) {
			var err error
			if sink, _, err = jobsmaniflex.Mount(s, inproc.New(), opt); err != nil {
				t.Fatal(err)
			}
		},
	})
	return srv, sink
}

// statusOfEach writes one status row per status through the sink.
func statusOfEach(t *testing.T, sink jobs.StatusSink) {
	t.Helper()
	ctx := context.Background()
	for _, st := range []jobs.Status{jobs.StatusEnqueued, jobs.StatusRunning, jobs.StatusFailed,
		jobs.StatusSucceeded, jobs.StatusDead, jobs.StatusCancelled} {
		if err := sink.Transition(ctx, string(st), "", jobs.StatusEnqueued, jobs.StatusInfo{JobType: "t"}); err != nil {
			t.Fatal(err)
		}
		if st == jobs.StatusEnqueued {
			continue
		}
		if err := sink.Transition(ctx, string(st), jobs.StatusRunning, st, jobs.StatusInfo{JobType: "t", Attempt: 1}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJobsRetention_StatusPrune(t *testing.T) {
	ctx := context.Background()
	srv, sink := retentionServer(t, jobsmaniflex.MountOptions{})
	statusOfEach(t, sink)
	p, ok := sink.(jobsmaniflex.Pruner)
	if !ok {
		t.Fatal("the sink Mount returns is not a Pruner")
	}
	if n, err := p.Prune(ctx, time.Hour); err != nil || n != 0 {
		t.Errorf("Prune(1h) = %d, %v; want newer rows kept", n, err)
	}
	if got := statusRows(t, srv); got != everyJob {
		t.Fatalf("rows = %s, want all: nothing is removed unless asked", got)
	}
	time.Sleep(5 * time.Millisecond)
	if n, err := p.Prune(ctx, time.Millisecond); err != nil || n != 3 {
		t.Errorf("Prune = %d, %v; want the 3 finished rows", n, err)
	}
	if got, want := statusRows(t, srv), "[enqueued failed running]"; got != want {
		t.Errorf("left %s, want %s", got, want)
	}
}

func TestJobsRetention_StatusPruneTakesTheWholeBacklog(t *testing.T) {
	ctx := context.Background()
	srv, sink := retentionServer(t, jobsmaniflex.MountOptions{})
	const total = 450
	for i := range total {
		if err := sink.Transition(ctx, fmt.Sprint("j", i), jobs.StatusEnqueued, jobs.StatusRunning, jobs.StatusInfo{JobType: "t", Attempt: 1}); err != nil {
			t.Fatal(err)
		}
		if err := sink.Transition(ctx, fmt.Sprint("j", i), jobs.StatusRunning, jobs.StatusSucceeded, jobs.StatusInfo{JobType: "t", Attempt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Millisecond)
	if n, err := sink.(jobsmaniflex.Pruner).Prune(ctx, time.Millisecond); err != nil || n != total {
		t.Errorf("Prune = %d, %v; want %d", n, err, total)
	}
	if got := statusRows(t, srv); got != "[]" {
		t.Errorf("left %s", got)
	}
}

// With a retention set, finishing a job is what clears out the old ones.
func TestJobsRetention_StatusOption(t *testing.T) {
	ctx := context.Background()
	srv, sink := retentionServer(t, jobsmaniflex.MountOptions{Retention: 10 * time.Millisecond})
	finish := func(id string) {
		if err := sink.Transition(ctx, id, "", jobs.StatusEnqueued, jobs.StatusInfo{JobType: "t"}); err != nil {
			t.Fatal(err)
		}
		if err := sink.Transition(ctx, id, jobs.StatusRunning, jobs.StatusSucceeded, jobs.StatusInfo{JobType: "t", Attempt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	finish("old")
	time.Sleep(20 * time.Millisecond)
	finish("new")
	if got := statusRows(t, srv); got != "[new]" {
		t.Errorf("rows = %s, want [new]", got)
	}
}

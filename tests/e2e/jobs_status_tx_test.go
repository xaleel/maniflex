package e2e

// Audit JOB-14: with jobs/sql a job enqueued in a request's transaction is part
// of it, but its job_statuses row was written outside it, and a failure to write
// it was discarded. A rollback took the job and left the row, on "enqueued" for
// ever.
//
//	go test ./e2e/ -run TestJobsStatusTx

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/jobs"
	jobsmaniflex "github.com/xaleel/maniflex/jobs/maniflex"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

// lateQueue lets Mount wrap a queue whose database does not exist yet.
type lateQueue struct{ *jobssql.Queue }

// newStatusTxServer enqueues a job in the transaction of each POST /users, and
// fails the request afterwards while *fail is set.
func newStatusTxServer(t *testing.T, fail *bool) (*testutil.Server, *lateQueue) {
	t.Helper()
	raw := &lateQueue{}
	var queue jobs.Queue
	srv := testutil.NewServer(t, testutil.Options{
		Models: []any{testutil.User{}},
		Middleware: func(s *maniflex.Server) {
			var err error
			if _, queue, err = jobsmaniflex.Mount(s, raw); err != nil {
				t.Fatal(err)
			}
			s.Pipeline.Service.Register(maniflex.WithTransaction(nil), maniflex.ForModel("User"))
			s.Pipeline.DB.Register(func(ctx *maniflex.ServerContext, next func() error) error {
				if err := next(); err != nil {
					return err
				}
				if maniflex.TxFromContext(ctx.Ctx) == nil {
					t.Error("the request has no transaction; the test proves nothing")
				}
				if _, err := queue.Enqueue(ctx.Ctx, jobs.Job{ID: "j-" + ctx.Request.Header.Get("X-Case"), Type: "t", ActorID: "u1"}); err != nil {
					return err
				}
				if *fail {
					return errors.New("a later step failed")
				}
				return nil
			}, maniflex.ForModel("User"))
		},
	})
	db := rawDBOf(t, srv)
	if err := jobssql.Migrate(context.Background(), db, jobsDriver(), jobssql.WithTableName("status_tx_jobs")); err != nil {
		t.Fatal(err)
	}
	raw.Queue = jobssql.New(db, jobssql.WithTableName("status_tx_jobs"))
	return srv, raw
}

func postUser(srv *testutil.Server, name string) *testutil.Response {
	return srv.POST("/users", map[string]any{"name": name, "email": name + "@x.com", "password": "pw123456"},
		map[string]string{"X-Case": name})
}

func jobExists(q *lateQueue, id string) bool {
	_, err := q.Get(context.Background(), id)
	return err == nil
}

func TestJobsStatusTx_RowSharesTheJobsFate(t *testing.T) {
	fail := false
	srv, q := newStatusTxServer(t, &fail)

	postUser(srv, "kept").AssertStatus(http.StatusCreated)
	fail = true
	if r := postUser(srv, "undone"); r.Status < 500 {
		t.Fatalf("status %d, want the request to fail", r.Status)
	}

	if !jobExists(q, "j-kept") || jobExists(q, "j-undone") {
		t.Fatal("the jobs themselves did not follow the transaction")
	}
	if got := statusRows(t, srv); got != "[j-kept]" {
		t.Errorf("status rows = %s, want [j-kept]", got)
	}
}

// A status row that cannot be written is no reason to lose the job or the
// request: on Postgres the failed statement would otherwise abort the whole
// transaction. It has to be logged, though.
func TestJobsStatusTx_FailureIsLoggedAndHarmless(t *testing.T) {
	fail := false
	srv, q := newStatusTxServer(t, &fail)
	if _, err := rawDBOf(t, srv).Exec(`DROP TABLE job_statuses`); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	postUser(srv, "nostatus").AssertStatus(http.StatusCreated)
	if !jobExists(q, "j-nostatus") {
		t.Error("the job was lost with its status row")
	}
	if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "j-nostatus") {
		t.Errorf("logged %q, want a WARN naming the job", log.String())
	}
}

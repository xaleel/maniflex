package e2e

// Cancel inside a transaction went through the pool. On SQLite it waited for the
// one write connection the transaction was holding, so it never returned; on
// Postgres it took effect even if the request then rolled back. Like Enqueue, it
// now belongs to the transaction.
//
//	go test ./e2e/ -run TestJobsCancelTx

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/jobs"
	jobsmaniflex "github.com/xaleel/maniflex/jobs/maniflex"
	jobssql "github.com/xaleel/maniflex/jobs/sql"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

func TestJobsCancelTx_FollowsTheTransaction(t *testing.T) {
	var (
		queue     jobs.Queue
		target    string
		fail      bool
		cancelErr error
	)
	raw := &lateQueue{}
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
				// The bound is only for the version that never returned.
				c, cancel := context.WithTimeout(ctx.Ctx, 5*time.Second)
				defer cancel()
				cancelErr = queue.(jobs.Cancellable).Cancel(c, target)
				if fail {
					return errors.New("a later step failed")
				}
				return nil
			}, maniflex.ForModel("User"))
		},
	})
	db := rawDBOf(t, srv)
	ctx := context.Background()
	if err := jobssql.Migrate(ctx, db, jobsDriver(), jobssql.WithTableName("cancel_tx_jobs")); err != nil {
		t.Fatal(err)
	}
	raw.Queue = jobssql.New(db, jobssql.WithTableName("cancel_tx_jobs"))
	var err error
	if target, err = queue.Enqueue(ctx, jobs.Job{Type: "t"}); err != nil {
		t.Fatal(err)
	}
	expect := func(when string, want jobs.Status) {
		t.Helper()
		st, err := raw.Get(ctx, target)
		if err != nil || st.Status != want {
			t.Errorf("%s: the job is %q (err %v), want %s", when, st.Status, err, want)
		}
		var row string
		if err := db.QueryRow(ph(`SELECT status FROM job_statuses WHERE id=?`), target).Scan(&row); err != nil || row != string(want) {
			t.Errorf("%s: its status row is %q (err %v), want %s", when, row, err, want)
		}
	}

	fail = true
	if r := postUser(srv, "undone"); r.Status < 500 {
		t.Fatalf("status %d, want the request to fail", r.Status)
	}
	if cancelErr != nil {
		t.Errorf("Cancel: %v", cancelErr)
	}
	expect("after a rollback", jobs.StatusEnqueued)

	fail = false
	postUser(srv, "kept").AssertStatus(http.StatusCreated)
	if cancelErr != nil {
		t.Errorf("Cancel: %v", cancelErr)
	}
	expect("after a commit", jobs.StatusCancelled)

	// A job that cannot be cancelled is still reported, and is the caller's to
	// handle: the request goes on.
	postUser(srv, "again").AssertStatus(http.StatusCreated)
	if cancelErr == nil {
		t.Error("cancelling a cancelled job reported success")
	}

	// Nor does a status row that cannot be written undo the cancel or, on
	// Postgres, abort the request's transaction.
	if target, err = queue.Enqueue(ctx, jobs.Job{Type: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE job_statuses`); err != nil {
		t.Fatal(err)
	}
	postUser(srv, "nostatus").AssertStatus(http.StatusCreated)
	if st, err := raw.Get(ctx, target); err != nil || st.Status != jobs.StatusCancelled {
		t.Errorf("without a status table the job is %q (err %v), want cancelled", st.Status, err)
	}
}

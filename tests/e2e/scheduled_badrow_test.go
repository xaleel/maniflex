package e2e

// Audit JOB-10: a scheduled action that fails on one row rolled back its model's
// whole batch, and the next tick read the same rows and failed again. One row
// that could not be deleted stopped every scheduled action on the model for good.
//
//	go test ./e2e/ -run TestScheduledBadRow

import (
	"context"
	stdsql "database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/db/sqlcore"
	"github.com/xaleel/maniflex/scheduled"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

type badRowDoc struct {
	maniflex.BaseModel
	State   string     `json:"state"    db:"state"    mfx:"filterable"`
	PurgeAt *time.Time `json:"purge_at" db:"purge_at" mfx:"scheduled;hard-delete"`
	FlipAt  *time.Time `json:"flip_at"  db:"flip_at"  mfx:"scheduled;field=state;to=done"`
}

type badRowSetup struct {
	srv    *testutil.Server
	meta   *maniflex.ModelMeta
	runner *scheduled.Runner
	hooks  []string
	onSet  func(id string)
}

func newBadRowSetup(t *testing.T) *badRowSetup {
	t.Helper()
	return newBadRowSetupOf(t, 100)
}

func newBadRowSetupOf(t *testing.T, batchSize int) *badRowSetup {
	t.Helper()
	s := &badRowSetup{srv: testutil.NewServer(t, testutil.Options{Models: []any{badRowDoc{}}})}
	server := s.srv.ManiflexServer()
	s.meta, _ = server.Registry().Get("badRowDoc")
	var err error
	s.runner, err = scheduled.New(server, scheduled.Config{
		Interval: time.Hour, BatchSize: batchSize,
		OnDelete:   func(_, id string) { s.hooks = append(s.hooks, "delete "+id) },
		OnSetField: func(_, id, _, _ string) { s.hooks = append(s.hooks, "set "+id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *badRowSetup) create(t *testing.T, column string) string {
	t.Helper()
	row, err := s.srv.ManiflexServer().DB().Create(context.Background(), s.meta, map[string]any{
		"state": "new", column: maniflex.CanonicalTime(time.Now().Add(-time.Hour)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(maniflex.RecordToMap(s.meta, row)["id"])
}

// pin makes a row impossible to delete, by having another table refer to it.
func (s *badRowSetup) pin(t *testing.T, id string) {
	t.Helper()
	db := rawDBOf(t, s.srv)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS bad_row_child (doc_id TEXT REFERENCES ` + s.meta.TableName + `(id))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ph(`INSERT INTO bad_row_child (doc_id) VALUES (?)`), id); err != nil {
		t.Fatal(err)
	}
}

func (s *badRowSetup) exists(id string) bool {
	_, err := s.srv.ManiflexServer().DB().FindByID(context.Background(), s.meta, id, &maniflex.QueryParams{Page: 1, Limit: 1})
	return err == nil
}

func TestScheduledBadRow_OthersAreStillProcessed(t *testing.T) {
	s := newBadRowSetup(t)
	before, bad, after, flip := s.create(t, "purge_at"), s.create(t, "purge_at"), s.create(t, "purge_at"), s.create(t, "flip_at")
	s.pin(t, bad)

	rep, err := s.runner.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != 2 || rep.Updated != 1 || rep.PerModel["badRowDoc"] != (scheduled.ModelCount{Deleted: 2, Updated: 1}) {
		t.Errorf("report = %+v, want 2 deleted and 1 updated", rep)
	}
	if s.exists(before) || s.exists(after) || !s.exists(bad) {
		t.Errorf("rows left: before=%v bad=%v after=%v, want only the bad one", s.exists(before), s.exists(bad), s.exists(after))
	}
	if len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0].Error(), bad) {
		t.Errorf("Errors = %v, want one naming row %s", rep.Errors, bad)
	}
	// Each committed action fires its hook once, and the failed one none.
	slices.Sort(s.hooks)
	want := []string{"delete " + before, "delete " + after, "set " + flip}
	slices.Sort(want)
	if !slices.Equal(s.hooks, want) {
		t.Errorf("hooks = %v, want %v", s.hooks, want)
	}

	// The next tick meets the bad row again, and still does new work.
	late := s.create(t, "purge_at")
	if rep, _ := s.runner.Sweep(context.Background()); rep.Deleted != 1 || len(rep.Errors) != 1 || s.exists(late) {
		t.Errorf("second tick: %+v, want the new row deleted and one error", rep)
	}
}

// Many bad rows must not flood the report.
func TestScheduledBadRow_ErrorsAreCapped(t *testing.T) {
	s := newBadRowSetup(t)
	for range 30 {
		s.pin(t, s.create(t, "purge_at"))
	}
	rep, _ := s.runner.Sweep(context.Background())
	if len(rep.Errors) != 11 || !strings.Contains(rep.Errors[10].Error(), "20 more") {
		t.Errorf("%d errors, last %v; want 10 and a count of the other 20", len(rep.Errors), rep.Errors[max(0, len(rep.Errors)-1)])
	}
}

// A whole batch of rows that always fail was read again on every tick, and nothing
// behind it was ever reached.
func TestScheduledBadRow_AFullBatchDoesNotHideTheRest(t *testing.T) {
	for _, size := range []int{1, 3} {
		t.Run(fmt.Sprintf("BatchSize=%d", size), func(t *testing.T) {
			s := newBadRowSetupOf(t, size)
			for range 2 * size {
				s.pin(t, s.create(t, "purge_at"))
			}
			good, flip := s.create(t, "purge_at"), s.create(t, "flip_at")
			for tick := 1; tick <= 2; tick++ {
				rep, err := s.runner.Sweep(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				// Each bad row is tried and reported once a tick, and with everything
				// due looked at there is no backlog.
				if len(rep.Errors) != 2*size || rep.Truncated {
					t.Errorf("tick %d: %d errors, Truncated=%v, want %d and false: %v", tick, len(rep.Errors), rep.Truncated, 2*size, rep.Errors)
				}
			}
			if s.exists(good) {
				t.Error("the row behind the bad ones was not deleted")
			}
			slices.Sort(s.hooks)
			if want := []string{"delete " + good, "set " + flip}; !slices.Equal(s.hooks, want) {
				t.Errorf("hooks = %v, want %v", s.hooks, want)
			}
		})
	}
}

// Reading on is bounded, and only failures cause it: a plain backlog still drains
// one batch per tick.
func TestScheduledBadRow_ReadingOnIsBounded(t *testing.T) {
	s := newBadRowSetupOf(t, 2)
	for range 25 {
		s.pin(t, s.create(t, "purge_at"))
	}
	rep, _ := s.runner.Sweep(context.Background())
	if !rep.Truncated || len(rep.Errors) != 11 || !strings.Contains(rep.Errors[10].Error(), "10 more") {
		t.Errorf("Truncated=%v, errors %v; want a backlog after 10 batches of 2, all failed", rep.Truncated, rep.Errors)
	}

	s = newBadRowSetupOf(t, 2)
	for range 5 {
		s.create(t, "purge_at")
	}
	if rep, _ := s.runner.Sweep(context.Background()); rep.Deleted != 2 || !rep.Truncated {
		t.Errorf("a backlog with no failures: %+v, want 2 deleted and Truncated", rep)
	}
}

// failLaterRead lets the first read of purge_at through and breaks the next.
type failLaterRead struct {
	maniflex.DBAdapter
	reads  int
	panics bool
}

func (a *failLaterRead) FindMany(ctx context.Context, m *maniflex.ModelMeta, q *maniflex.QueryParams) ([]any, int64, error) {
	if q.Filters[0].Field == "purge_at" {
		if a.reads++; a.reads == 2 {
			if a.panics {
				panic("read broke")
			}
			return nil, 0, fmt.Errorf("read broke")
		}
	}
	return a.DBAdapter.FindMany(ctx, m, q)
}

// withBrokenRead returns a runner over the same database, reading through a
// failLaterRead, with a BatchSize of 1.
func (s *badRowSetup) withBrokenRead(t *testing.T, panics bool) (*failLaterRead, *scheduled.Runner) {
	t.Helper()
	broken := &failLaterRead{DBAdapter: s.srv.ManiflexServer().DB(), panics: panics}
	server := maniflex.New(maniflex.Config{})
	server.MustRegister(badRowDoc{})
	server.SetDB(broken)
	runner, err := scheduled.New(server, scheduled.Config{
		BatchSize: 1, OnSetField: func(_, id, _, _ string) { s.onSet(id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return broken, runner
}

// A failure with nothing waiting behind it costs no second read.
func TestScheduledBadRow_NoBacklogNoSecondRead(t *testing.T) {
	s := newBadRowSetupOf(t, 1)
	s.pin(t, s.create(t, "purge_at"))
	reads, runner := s.withBrokenRead(t, false)
	if rep, _ := runner.Sweep(context.Background()); reads.reads != 1 || len(rep.Errors) != 1 {
		t.Errorf("%d reads, errors %v; want 1 and the bad row", reads.reads, rep.Errors)
	}
}

// What the first batch committed is reported, and its hooks fire, even if reading
// on then goes wrong.
func TestScheduledBadRow_LaterErrorKeepsEarlierWork(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(fmt.Sprintf("panics=%v", panics), func(t *testing.T) {
			s := newBadRowSetupOf(t, 1)
			s.pin(t, s.create(t, "purge_at"))
			s.pin(t, s.create(t, "purge_at"))
			flip := s.create(t, "flip_at")
			broken, runner := s.withBrokenRead(t, panics)
			var hooks []string
			s.onSet = func(id string) { hooks = append(hooks, id) }
			rep, _ := runner.Sweep(context.Background())
			if broken.reads != 2 {
				t.Fatalf("%d reads, want 2", broken.reads)
			}
			if rep.Updated != 1 || !rep.Truncated || !slices.Equal(hooks, []string{flip}) {
				t.Errorf("report %+v, hooks %v; want the committed update in both", rep, hooks)
			}
			if len(rep.Errors) != 2 || !strings.Contains(rep.Errors[1].Error(), "read broke") {
				t.Errorf("Errors = %v, want the bad row and the broken read", rep.Errors)
			}
		})
	}
}

func rawDBOf(t *testing.T, srv *testutil.Server) *stdsql.DB {
	t.Helper()
	a, ok := srv.ManiflexServer().DB().(*sqlcore.Adapter)
	if !ok {
		t.Fatalf("expected *sqlcore.Adapter, got %T", srv.ManiflexServer().DB())
	}
	return a.WriteDB()
}

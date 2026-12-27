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
}

func newBadRowSetup(t *testing.T) *badRowSetup {
	t.Helper()
	s := &badRowSetup{srv: testutil.NewServer(t, testutil.Options{Models: []any{badRowDoc{}}})}
	server := s.srv.ManiflexServer()
	s.meta, _ = server.Registry().Get("badRowDoc")
	var err error
	s.runner, err = scheduled.New(server, scheduled.Config{
		Interval: time.Hour, BatchSize: 100,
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

func rawDBOf(t *testing.T, srv *testutil.Server) *stdsql.DB {
	t.Helper()
	a, ok := srv.ManiflexServer().DB().(*sqlcore.Adapter)
	if !ok {
		t.Fatalf("expected *sqlcore.Adapter, got %T", srv.ManiflexServer().DB())
	}
	return a.WriteDB()
}

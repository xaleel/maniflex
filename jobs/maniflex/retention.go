package jobsmaniflex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	maniflex "github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/jobs"
)

const (
	pruneBatch = 200
	// pruneBudget bounds how long a sweep may hold up the job it runs after. One
	// that runs out carries on after pruneRetry.
	pruneBudget = 2 * time.Second
	pruneRetry  = 10 * time.Second
)

// Pruner deletes old status rows. The StatusSink that Mount returns implements it.
type Pruner interface {
	// Prune deletes the rows of jobs that succeeded, died or were cancelled more
	// than olderThan ago, and returns how many it deleted. It works in batches; if
	// it fails part-way, the batches already deleted stay deleted.
	Prune(ctx context.Context, olderThan time.Duration) (int64, error)
}

func (s *maniflexStatusSink) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	n, _, err := s.prune(ctx, olderThan, 0)
	return n, err
}

// prune stops early once budget has passed, unless that is 0, and reports whether
// it finished.
func (s *maniflexStatusSink) prune(ctx context.Context, olderThan, budget time.Duration) (deleted int64, done bool, err error) {
	db := s.srv.DB()
	if db == nil || s.meta == nil {
		return 0, false, fmt.Errorf("jobs/maniflex: StatusSink not initialised (DB not set)")
	}
	start := time.Now()
	finished := &maniflex.QueryParams{Page: 1, Limit: pruneBatch, Filters: []*maniflex.FilterExpr{
		{Field: "status", Operator: maniflex.OpIn, Group: -1,
			Value: fmt.Sprintf("%s,%s,%s", jobs.StatusSucceeded, jobs.StatusDead, jobs.StatusCancelled)},
		{Field: "completed_at", Operator: maniflex.OpLt, Value: start.Add(-olderThan), Group: -1},
	}}
	for {
		rows, _, err := db.FindMany(ctx, s.meta, finished)
		if err != nil {
			return deleted, false, fmt.Errorf("jobs/maniflex: prune: %w", err)
		}
		if err := s.deleteRows(ctx, db, rows); err != nil {
			return deleted, false, fmt.Errorf("jobs/maniflex: prune: %w", err)
		}
		deleted += int64(len(rows))
		if len(rows) < pruneBatch {
			return deleted, true, nil
		}
		if budget > 0 && time.Since(start) > budget {
			return deleted, false, nil
		}
	}
}

func (s *maniflexStatusSink) deleteRows(ctx context.Context, db maniflex.DBAdapter, rows []any) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	for _, row := range rows {
		id := fmt.Sprint(maniflex.RecordToMap(s.meta, row)["id"])
		// Another replica may have deleted it since it was read.
		if err := tx.Delete(ctx, s.meta, id); err != nil && !errors.Is(err, maniflex.ErrNotFound) {
			return err
		}
	}
	return tx.Commit()
}

// applyRetention prunes if MountOptions.Retention asks for it and it is due. A
// failure is logged: the transition it follows has been recorded.
func (s *maniflexStatusSink) applyRetention(ctx context.Context) {
	if s.retention <= 0 {
		return
	}
	now := time.Now()
	s.pruneMu.Lock()
	due := !now.Before(s.nextPrune)
	if due {
		s.nextPrune = now.Add(min(s.retention/10, time.Hour))
	}
	s.pruneMu.Unlock()
	if !due {
		return
	}
	_, done, err := s.prune(ctx, s.retention, pruneBudget)
	if err != nil {
		slog.Default().Warn("jobs/maniflex: deleting old status rows failed", slog.String("error", err.Error()))
		return
	}
	if !done {
		s.pruneMu.Lock()
		if next := time.Now().Add(pruneRetry); next.Before(s.nextPrune) {
			s.nextPrune = next
		}
		s.pruneMu.Unlock()
	}
}

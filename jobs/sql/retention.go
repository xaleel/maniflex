package sql

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	pruneBatch = 1000
	// pruneBudget bounds how long a sweep may hold up the Dequeue it runs in. One
	// that runs out carries on after pruneRetry.
	pruneBudget = 2 * time.Second
	pruneRetry  = 10 * time.Second
)

// WithRetention makes the queue delete jobs that finished — succeeded, dead or
// cancelled — more than d ago. Without it, the default, their rows are kept for
// ever. Jobs waiting, running or due a retry are never deleted.
//
// Whichever process calls Dequeue does the deleting, at intervals of d/10, an
// hour at most. To delete on a schedule of your own, call Prune instead.
func WithRetention(d time.Duration) Option { return func(c *config) { c.retention = d } }

// Prune deletes jobs that succeeded, died or were cancelled more than olderThan
// ago, and returns how many it deleted. It works in batches, so it does not hold
// a long transaction; if it fails part-way, what it has deleted stays deleted.
func (q *Queue) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	n, _, err := q.prune(ctx, olderThan, 0)
	return n, err
}

// prune stops early once budget has passed, unless that is 0, and reports whether
// it finished.
func (q *Queue) prune(ctx context.Context, olderThan, budget time.Duration) (deleted int64, done bool, err error) {
	start := time.Now()
	lock := ""
	if q.isPG {
		lock = " FOR UPDATE SKIP LOCKED" // replicas pruning together share the work
	}
	for {
		p := q.newPH()
		res, err := q.db.ExecContext(ctx, q.q(fmt.Sprintf(`DELETE FROM "job_queue" WHERE "id" IN (
    SELECT "id" FROM "job_queue"
    WHERE "status" IN ('succeeded','dead','cancelled') AND "updated_at" < %s
    LIMIT %d%s
)`, p.Add(ts(start.Add(-olderThan))), pruneBatch, lock)), p.Args()...)
		if err != nil {
			return deleted, false, fmt.Errorf("jobs/sql: prune: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, false, fmt.Errorf("jobs/sql: prune: %w", err)
		}
		deleted += n
		if n < pruneBatch {
			return deleted, true, nil
		}
		if budget > 0 && time.Since(start) > budget {
			return deleted, false, nil
		}
	}
}

// applyRetention prunes if WithRetention asks for it and it is due. A failure is
// logged: it must not keep jobs from running.
func (q *Queue) applyRetention(ctx context.Context) {
	if q.retention <= 0 {
		return
	}
	now := time.Now()
	q.pruneMu.Lock()
	due := !now.Before(q.nextPrune)
	if due {
		q.nextPrune = now.Add(min(q.retention/10, time.Hour))
	}
	q.pruneMu.Unlock()
	if !due {
		return
	}
	_, done, err := q.prune(ctx, q.retention, pruneBudget)
	if err != nil {
		slog.Default().Warn("jobs/sql: deleting finished jobs failed",
			slog.String("table", q.table), slog.String("error", err.Error()))
		return
	}
	if !done {
		q.pruneMu.Lock()
		if next := time.Now().Add(pruneRetry); next.Before(q.nextPrune) {
			q.nextPrune = next
		}
		q.pruneMu.Unlock()
	}
}

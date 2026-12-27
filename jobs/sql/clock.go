package sql

import (
	"context"
	"log/slog"
	"time"
)

const (
	clockRefresh = time.Minute
	clockTimeout = 5 * time.Second
)

// leaseNow returns the time leases are measured by: the database's on Postgres,
// where the replicas comparing them may run on hosts whose clocks disagree. A
// replica that ran ahead took its peers' jobs from them that much early (audit
// JOB-12). SQLite has one host, so there it is this process's clock.
//
// The database is asked once a minute, and time since then is counted by the
// monotonic clock. While it cannot be asked, the last reading serves, or this
// process's clock if there is none.
//
// not_before is not a lease: producers write it by their own clock, and so it is
// compared to this process's.
func (q *Queue) leaseNow(ctx context.Context) time.Time {
	if !q.isPG {
		return time.Now()
	}
	q.clockMu.Lock()
	stale := q.clockAsked.IsZero() || time.Since(q.clockAsked) >= clockRefresh
	if stale {
		q.clockAsked = time.Now() // claims the refresh; others use the last reading
	}
	q.clockMu.Unlock()

	if stale {
		askCtx, cancel := context.WithTimeout(ctx, clockTimeout)
		defer cancel()
		var db time.Time
		sent := time.Now()
		err := q.db.QueryRowContext(askCtx, `SELECT clock_timestamp()`).Scan(&db)
		if err == nil {
			// Taken to be the database's time halfway through the round trip.
			local := sent.Add(time.Since(sent) / 2)
			q.clockMu.Lock()
			q.clockDB, q.clockLocal = db, local
			q.clockMu.Unlock()
		} else if ctx.Err() == nil {
			slog.Default().Warn("jobs/sql: reading the database clock failed, leases may be off by the clock skew",
				slog.String("table", q.table), slog.String("error", err.Error()))
		}
	}

	q.clockMu.Lock()
	defer q.clockMu.Unlock()
	if q.clockDB.IsZero() {
		return time.Now()
	}
	return q.clockDB.Add(time.Since(q.clockLocal))
}

package scheduled

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/xaleel/maniflex"
)

// hook kinds collected during a sweep, fired after the per-model tx commits.
const (
	hookDelete = iota
	hookSetField
)

// hookCall is a deferred user-hook invocation, recorded while a model's tx is
// open and fired only after that tx commits.
type hookCall struct {
	kind      int
	model, id string
	field, to string
}

// todo is one action due on one row.
type todo struct {
	id   string
	spec maniflex.ScheduledSpec
	n    int // the spec's index in meta.Scheduled
}

// modelResult is the outcome of one sweepModel call.
type modelResult struct {
	deleted   int
	updated   int
	skipped   int  // rows an action could no longer touch (0 rows) — idempotent no-ops
	truncated bool // a spec had more rows due than this tick took on
	hooks     []hookCall
	errors    []error // the first maxRowErrors failed rows, and what ended the sweep early
	failed    []todo  // every action that failed on its own, after its batch did
}

func (res *modelResult) add(one modelResult) {
	res.deleted += one.deleted
	res.updated += one.updated
	res.skipped += one.skipped
	res.hooks = append(res.hooks, one.hooks...)
}

// fail records that w failed by itself.
func (res *modelResult) fail(w todo, err error) {
	res.failed = append(res.failed, w)
	if len(res.failed) <= maxRowErrors {
		res.errors = append(res.errors, err)
	}
}

const (
	// maxRowErrors is how many failed rows of a model are reported one by one.
	maxRowErrors = 10
	// maxBatches is how many batches a spec may read in one tick when rows fail.
	maxBatches = 10
	// maxExcluded is how many failed rows a due query may leave out. Each is a bind
	// variable, of which SQLite allows 32766 and Postgres 65535.
	maxExcluded = 30000
)

// sweepModel sweeps one model: it claims due rows for every scheduled spec via
// the adapter's filtered read path, then applies each action inside a single
// transaction so the batch is atomic per model. If that fails, each action is
// applied in a transaction of its own instead, so a row that cannot be changed
// does not hold back the others.
//
// Failed rows stay due. A spec with more rows due than its batch held therefore
// reads another batch if any failed, up to maxBatches: with as many bad rows as a
// batch holds, every tick would otherwise read those and never the ones behind.
//
// Reads happen before each transaction opens (a committed snapshot); writes all
// happen inside it. Every write is idempotent — safe to re-run and to run on
// concurrent replicas — though without a Config.Locker a set-field transition
// still fires its hook once per replica that commits it.
//
// An error ends the model's sweep, and is reported beside what was committed
// before it.
func (r *Runner) sweepModel(ctx context.Context, meta *maniflex.ModelMeta, now time.Time) (res modelResult) {
	// A panic in the adapter, MapToRecord, or a Tx op is contained here as a
	// per-model error so Sweep records it and moves on to the next model rather
	// than aborting the whole tick. applyBatch defers its tx.Rollback deeper in the
	// stack, so that runs first on unwind — a mid-tx panic leaves nothing partial.
	defer func() {
		p := recover()
		if more := len(res.failed) - maxRowErrors; more > 0 {
			res.errors = append(res.errors, fmt.Errorf("scheduled: model %s: %d more rows failed", meta.Name, more))
		}
		if p != nil {
			r.cfg.Logger.Error("scheduled: model sweep panicked; recovered",
				slog.String("model", meta.Name),
				slog.Any("panic", p),
				slog.String("stack", string(debug.Stack())),
			)
			res.errors = append(res.errors, fmt.Errorf("scheduled: model %s panicked: %v", meta.Name, p))
		}
	}()

	specs := meta.Scheduled()
	backlog := make([]bool, len(specs))      // more rows are due than were read
	excluded := make([][]string, len(specs)) // rows that failed this tick
	reading := make([]int, len(specs))
	for n := range specs {
		reading[n] = n
	}
	for batch := 1; len(reading) > 0; batch++ {
		// ── Phase 1: collect due rows (reads, no tx) ──────────────────────────
		var work []todo
		for _, n := range reading {
			rows, _, err := r.db.FindMany(ctx, meta, r.dueQuery(specs[n], now, excluded[n]))
			if err != nil {
				res.errors = append(res.errors, fmt.Errorf("scheduled: model %s find due rows: %w", meta.Name, err))
				return res
			}
			// dueQuery reads one row beyond BatchSize: an overflow means this spec
			// has a backlog this batch can't fully drain. Process only BatchSize, and
			// flag it so the tick isn't silently pacing behind (SCHED-8).
			if backlog[n] = len(rows) > r.cfg.BatchSize; backlog[n] {
				rows = rows[:r.cfg.BatchSize]
			}
			for _, row := range rows {
				work = append(work, todo{id: fmt.Sprint(maniflex.RecordToMap(meta, row)["id"]), spec: specs[n], n: n})
			}
		}

		// ── Phase 2: apply every action in one transaction ────────────────────
		before := len(res.failed)
		if err := r.apply(ctx, meta, work, now, &res); err != nil {
			res.errors = append(res.errors, err)
			return res
		}
		res.truncated = slices.Contains(backlog, true)

		// ── Phase 3: read on where failed rows took the place of others ───────
		reading = nil
		if batch == maxBatches || ctx.Err() != nil {
			break
		}
		for _, w := range res.failed[before:] {
			excluded[w.n] = append(excluded[w.n], w.id)
			if backlog[w.n] && !slices.Contains(reading, w.n) {
				reading = append(reading, w.n)
			}
		}
		reading = slices.DeleteFunc(reading, func(n int) bool { return len(excluded[n]) > maxExcluded })
	}
	if res.truncated {
		r.cfg.Logger.Warn("scheduled: due backlog exceeds BatchSize; the rest waits for the next tick",
			slog.String("model", meta.Name),
			slog.Int("batch_size", r.cfg.BatchSize),
		)
	}
	return res
}

// apply performs work in one transaction or, if that fails, one for each item. It
// returns an error, having changed nothing, only if ctx ended.
func (r *Runner) apply(ctx context.Context, meta *maniflex.ModelMeta, work []todo, now time.Time, res *modelResult) error {
	if len(work) == 0 {
		return nil
	}
	all, err := r.applyBatch(ctx, meta, work, now)
	switch {
	case err == nil:
		res.add(all)
		return nil
	case ctx.Err() != nil:
		return err
	case len(work) == 1:
		res.fail(work[0], err)
		return nil
	}
	// One bad row undid the batch, and would again on every later tick, since the
	// same rows stay due. On its own it holds back nothing but itself (audit
	// JOB-10).
	r.cfg.Logger.Warn("scheduled: batch failed, applying its rows one at a time",
		slog.String("model", meta.Name),
		slog.String("error", err.Error()),
	)
	for _, w := range work {
		one, err := r.applyBatch(ctx, meta, []todo{w}, now)
		if err != nil {
			res.fail(w, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		res.add(one)
	}
	return nil
}

// applyBatch performs work in one transaction, so that it takes effect as a whole
// or, on an error, not at all.
func (r *Runner) applyBatch(ctx context.Context, meta *maniflex.ModelMeta, work []todo, now time.Time) (modelResult, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return modelResult{}, fmt.Errorf("scheduled: model %s begin tx: %w", meta.Name, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful Commit

	var res modelResult
	for _, w := range work {
		err := r.applyAction(ctx, tx, meta, w.id, w.spec, now, &res)
		if errors.Is(err, maniflex.ErrNotFound) {
			// The row was already actioned earlier this tick (a delete short-
			// circuiting a later same-row spec), already soft-deleted, removed by a
			// concurrent replica, or no longer due once locked (a concurrent edit
			// moved the guard off `from` or un-scheduled it — SCHED-4). Any of these
			// is an idempotent no-op, not a batch failure. Skip it: one gone row
			// must not roll the whole model batch back and starve every other due
			// row forever (SCHED-2).
			res.skipped++
			continue
		}
		if err != nil {
			return modelResult{}, fmt.Errorf("scheduled: model %s apply to row %s: %w", meta.Name, w.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return modelResult{}, fmt.Errorf("scheduled: model %s commit: %w", meta.Name, err)
	}
	return res, nil
}

// dueQuery builds the QueryParams that selects rows due for one spec. The
// FilterExprs are built in Go, bypassing HTTP filterability validation. It leaves
// out the rows in excluded by id: paging would need an ORDER BY, which could cost
// the ordinary query its index.
func (r *Runner) dueQuery(spec maniflex.ScheduledSpec, now time.Time, excluded []string) *maniflex.QueryParams {
	// now is passed as-is: the query builder writes a time-typed filter value in
	// the fixed-width form the adapters store, which is what makes the
	// lexicographic TEXT comparison of this due-check bound correct on SQLite.
	// This used to be formatted here because only a parsed ?filter= was
	// normalised.
	filters := []*maniflex.FilterExpr{
		{Field: spec.Column, Operator: maniflex.OpLte, Value: now, Group: -1},
		{Field: spec.Column, Operator: maniflex.OpNotNull, Group: -1},
	}
	if spec.Action == maniflex.SchedSetField {
		if spec.HasFrom {
			// Act only while the field still holds the guard value. Once it has
			// moved off `from`, the row no longer matches — idempotent.
			filters = append(filters, &maniflex.FilterExpr{
				Field: spec.Field, Operator: maniflex.OpEq, Value: spec.From, Group: -1,
			})
		} else {
			// No guard: skip rows already at the target value — idempotent.
			filters = append(filters, &maniflex.FilterExpr{
				Field: spec.Field, Operator: maniflex.OpNeq, Value: spec.To, Group: -1,
			})
		}
	}
	if len(excluded) > 0 {
		filters = append(filters, &maniflex.FilterExpr{
			Field: "id", Operator: maniflex.OpNotIn, Value: strings.Join(excluded, ","), Group: -1,
		})
	}
	// Read one past BatchSize so sweepModel can tell a full batch (exactly
	// BatchSize due, drained fully) from a backlog (more than BatchSize due) and
	// set Report.Truncated without a false positive at exactly BatchSize (SCHED-8).
	return &maniflex.QueryParams{Page: 1, Limit: r.cfg.BatchSize + 1, Filters: filters}
}

// applyAction performs one spec's action against one row inside tx and records
// the deferred hook.
//
// The Phase-1 due read ran outside any transaction, so before mutating we lock
// the row with FindByIDForUpdate and re-assert the due predicate against the
// locked state (stillDue). This closes the write-time TOCTOU (SCHED-4): a user
// who moved the guard field off `from`, or nulled the timestamp to un-schedule,
// after Phase 1 is not silently clobbered. A row that is gone or no longer due
// returns ErrNotFound and funnels into the caller's skip path (SCHED-2).
func (r *Runner) applyAction(
	ctx context.Context, tx maniflex.Tx, meta *maniflex.ModelMeta,
	id string, spec maniflex.ScheduledSpec, now time.Time, res *modelResult,
) error {
	locked, err := tx.FindByIDForUpdate(ctx, meta, id)
	if err != nil {
		return err // ErrNotFound (gone / soft-deleted) → skipped by the caller
	}
	if !stillDue(meta, locked, spec, now) {
		return maniflex.ErrNotFound // guard moved or un-scheduled since Phase 1 → skip
	}

	switch spec.Action {
	case maniflex.SchedSoftDelete:
		if err := tx.Delete(ctx, meta, id); err != nil {
			return err
		}
		res.deleted++
		res.hooks = append(res.hooks, hookCall{kind: hookDelete, model: meta.Name, id: id})

	case maniflex.SchedHardDelete:
		hd, ok := tx.(hardDeleter)
		if !ok {
			return fmt.Errorf("transaction does not support hard delete")
		}
		if err := hd.HardDelete(ctx, meta, id); err != nil {
			return err
		}
		res.deleted++
		res.hooks = append(res.hooks, hookCall{kind: hookDelete, model: meta.Name, id: id})

	case maniflex.SchedSetField:
		data := map[string]any{spec.Field: spec.To}
		rec, _ := maniflex.MapToRecord(meta, data)
		if _, err := tx.Update(ctx, meta, id, rec, map[string]struct{}{spec.Field: {}}); err != nil {
			return err
		}
		res.updated++
		res.hooks = append(res.hooks, hookCall{
			kind: hookSetField, model: meta.Name, id: id, field: spec.Field, to: spec.To,
		})
	}
	return nil
}

// stillDue re-checks a locked row against the spec's due predicate — the same
// conditions dueQuery applied in Phase 1, re-asserted now that the row is locked
// so a concurrent edit landed since the Phase-1 read cannot be clobbered.
func stillDue(meta *maniflex.ModelMeta, record any, spec maniflex.ScheduledSpec, now time.Time) bool {
	m := maniflex.RecordToMap(meta, record)

	// The scheduled timestamp must still be non-null and in the past — a user may
	// have nulled or pushed it to un-schedule the row.
	col, ok := asTime(m[spec.Column])
	if !ok || col.After(now) {
		return false
	}

	// A set-field action must still satisfy its guard — a user may have moved the
	// field off `from`, or another sweep already set it to `to`.
	if spec.Action == maniflex.SchedSetField {
		cur := asString(m[spec.Field])
		if spec.HasFrom {
			return cur == spec.From
		}
		return cur != spec.To
	}
	return true
}

// asTime coerces a scheduled column value (a *time.Time from the record bridge)
// to a time.Time, reporting false for a nil pointer or an unexpected type.
func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, true
	case time.Time:
		return t, true
	}
	return time.Time{}, false
}

// asString renders a guard-field value the way dueQuery's OpEq/OpNeq filter
// compares it: enum/status columns arrive as string (or *string), and any other
// scalar falls back to its default formatting.
func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case *string:
		if s == nil {
			return ""
		}
		return *s
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

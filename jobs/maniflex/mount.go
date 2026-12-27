// Package jobsmaniflex (imported as jobs/maniflex) integrates the jobs package with the
// maniflex model layer (3C.4). It registers a StatusModel whose rows mirror job
// lifecycle state and exposes them through the standard REST endpoints with
// auth, filtering, pagination, and the existing audit log.
//
// Typical wiring:
//
//	sink, queue, err := jobsmaniflex.Mount(server, rawQueue)
//	if err != nil { log.Fatal(err) }
//	w, _ := jobs.NewWorker(jobs.WorkerConfig{
//	    Source:   queue.(jobs.Source),
//	    Handlers: handlers,
//	    Status:   sink,
//	})
//
// The returned queue wraps rawQueue: Enqueue/EnqueueAt/EnqueueBatch create an
// "enqueued" status row so callers can poll /job_statuses/:id immediately.
// When the inner queue implements jobs.Cancellable, Cancel also updates the row.
package jobsmaniflex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	maniflex "github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/jobs"
)

// writeBlocker rejects external create/update/delete requests on the StatusModel.
func writeBlocker(ctx *maniflex.ServerContext, next func() error) error {
	switch ctx.Operation {
	case maniflex.OpCreate, maniflex.OpUpdate, maniflex.OpDelete:
		ctx.Abort(http.StatusMethodNotAllowed, "JOB_STATUS_READONLY",
			"job status records are managed by the job worker and cannot be modified via the API")
		return nil
	}
	return next()
}

// makeForceFilter returns a middleware that restricts list/read to the caller's
// own actor_id (and tenant_id) unless they hold adminRole.
//
// The filters are marked Forced: it runs on the Auth step, which is before the
// Deserialize step that builds ctx.Query from the request, and only a Forced
// filter is carried across that rebuild — a plain one would be discarded, which
// is exactly what left this scope inert until v0.2.3 (P1-18). Forced is also the
// correct label regardless: this is a scope the server imposes, not a filter the
// client chose.
func makeForceFilter(adminRole string) maniflex.MiddlewareFunc {
	return func(ctx *maniflex.ServerContext, next func() error) error {
		if ctx.HasRole(adminRole) {
			return next()
		}
		// Fail closed. This used to be `|| ctx.Auth == nil`, which skipped the scope
		// entirely for an unauthenticated caller — so wherever these routes were
		// reachable without auth, a list returned every actor's and every tenant's
		// job metadata (audit JB-12). There is no actor to scope to without an
		// identity, and the only safe reading of "no identity" on a per-actor
		// resource is refusal, not an unscoped read. HasRole is nil-safe, so an
		// anonymous caller reaches here rather than passing as an admin.
		if ctx.Auth == nil {
			ctx.Abort(http.StatusUnauthorized, "UNAUTHORIZED",
				"job status records are scoped to the authenticated caller")
			return nil
		}
		if ctx.Query == nil {
			ctx.Query = &maniflex.QueryParams{Page: 1, Limit: 20}
		}
		ctx.Query.Filters = append(ctx.Query.Filters, &maniflex.FilterExpr{
			Field:    "actor_id",
			Operator: maniflex.OpEq,
			Value:    ctx.Auth.UserID,
			Forced:   true,
		})
		if ctx.Auth.TenantID != "" {
			ctx.Query.Filters = append(ctx.Query.Filters, &maniflex.FilterExpr{
				Field:    "tenant_id",
				Operator: maniflex.OpEq,
				Value:    ctx.Auth.TenantID,
				Forced:   true,
			})
		}
		return next()
	}
}

// StatusModel is a registered Maniflex model whose rows mirror job lifecycle state.
// List/read endpoints are available at /api/job_statuses and
// /api/job_statuses/{id}. Write endpoints (POST/PATCH/DELETE) are blocked by
// Mount's write-blocker middleware.
type StatusModel struct {
	maniflex.BaseModel
	Type        string     `json:"type"         db:"type"         mfx:"filterable,required,immutable"`
	Status      string     `json:"status"       db:"status"       mfx:"filterable,sortable,enum:enqueued|running|succeeded|failed|dead|cancelled"`
	ActorID     string     `json:"actor_id"     db:"actor_id"     mfx:"filterable,immutable"`
	TenantID    string     `json:"tenant_id"    db:"tenant_id"    mfx:"filterable,immutable"`
	Attempts    int        `json:"attempts"     db:"attempts"`
	Error       string     `json:"error"        db:"error"        mfx:"hidden"`
	ResultURL   string     `json:"result_url"   db:"result_url"`
	ResultMime  string     `json:"result_mime"  db:"result_mime"`
	StartedAt   *time.Time `json:"started_at"   db:"started_at"   mfx:"readonly,filterable,sortable"`
	CompletedAt *time.Time `json:"completed_at" db:"completed_at" mfx:"readonly,filterable,sortable"`
}

// MountOptions configures the StatusModel registration.
type MountOptions struct {
	// TableName overrides the default "job_statuses".
	TableName string

	// AdminRole is the role that bypasses the per-actor force-filter.
	// Default: "admin".
	AdminRole string

	// Retention is how long the row of a finished job — succeeded, dead or
	// cancelled — is kept. Older ones are deleted as further jobs finish. Default:
	// 0, which keeps them for ever. To delete on a schedule of your own, use Pruner.
	Retention time.Duration
}

// Mount registers StatusModel with server, installs the write-blocker and
// per-actor force-filter middlewares, and returns a StatusSink and a wrapped Queue.
//
// The returned StatusSink must be passed to jobs.WorkerConfig.Status.
// The returned Queue wraps q: each Enqueue/EnqueueAt/EnqueueBatch call creates an
// "enqueued" status row so clients can poll /job_statuses/:id immediately after
// enqueueing. When q implements jobs.Cancellable, Cancel updates the row to
// "cancelled". The optional capabilities q has (jobs.BlockingSource,
// jobs.LeaseRenewer, jobs.Requeuer, jobs.Inspector) carry over to the returned
// queue, so the worker can use them.
//
// If server.DB() is non-nil at call time (e.g. when called from testutil's
// Middleware hook after SetDB has run), AutoMigrate is called immediately so the
// job_statuses table exists. In the normal production flow — Mount before SetDB —
// AutoMigrate is deferred to server.Start().
func Mount(server *maniflex.Server, q jobs.Queue, opts ...MountOptions) (jobs.StatusSink, jobs.Queue, error) {
	if q == nil {
		return nil, nil, fmt.Errorf("jobs/maniflex: queue must not be nil")
	}

	opt := MountOptions{TableName: "job_statuses", AdminRole: "admin"}
	if len(opts) > 0 {
		if opts[0].TableName != "" {
			opt.TableName = opts[0].TableName
		}
		if opts[0].AdminRole != "" {
			opt.AdminRole = opts[0].AdminRole
		}
		opt.Retention = opts[0].Retention
	}
	if err := server.Register(StatusModel{}, maniflex.ModelConfig{
		TableName: opt.TableName,
		// A job-status list is read newest-first, so created_at stays part of
		// the query surface. BaseModel columns are readonly-only by default.
		BaseModelTags: map[string]string{"created_at": "filterable,sortable,index"},
		Middleware: &maniflex.ModelMiddleware{
			Validate: []maniflex.MiddlewareFunc{writeBlocker},
			Auth:     []maniflex.MiddlewareFunc{makeForceFilter(opt.AdminRole)},
		},
	}); err != nil {
		return nil, nil, fmt.Errorf("jobs/maniflex: register StatusModel: %w", err)
	}

	meta, ok := server.Registry().Get("StatusModel")
	if !ok {
		return nil, nil, fmt.Errorf("jobs/maniflex: StatusModel not in registry after Register")
	}

	// When the DB is already connected (e.g. called after testutil.SetDB), run
	// AutoMigrate now so the job_statuses table is created immediately. In the
	// normal production flow (Mount → SetDB → Start) AutoMigrate runs in Start.
	if db := server.DB(); db != nil {
		if err := db.AutoMigrate(context.Background(), server.Registry()); err != nil {
			return nil, nil, fmt.Errorf("jobs/maniflex: auto-migrate: %w", err)
		}
	}

	sink := &maniflexStatusSink{srv: server, meta: meta, retention: opt.Retention}

	return sink, wrapQueue(&statusQueue{inner: q, sink: sink}), nil
}

// wrapQueue returns sq with the optional capabilities its inner queue has. The
// Worker finds them by type assertion on its Source, so one the wrapper hides is
// silently off: without LeaseRenewer every job outlasting its lease was
// reclaimed and run twice (audit JOB-1).
//
// BlockingSource and Requeuer get a type each because the Worker behaves
// differently without them. LeaseRenewer, Inspector and Cancellable are always
// present on statusQueue, which answers for an inner queue that lacks them.
func wrapQueue(sq *statusQueue) jobs.Queue {
	_, blocking := sq.inner.(jobs.BlockingSource)
	_, requeues := sq.inner.(jobs.Requeuer)
	switch {
	case blocking && requeues:
		return &blockingRequeuingStatusQueue{blockingStatusQueue{sq}, requeuer{sq}}
	case blocking:
		return &blockingStatusQueue{sq}
	case requeues:
		return &requeuingStatusQueue{sq, requeuer{sq}}
	default:
		return sq
	}
}

// ── StatusSink implementation ─────────────────────────────────────────────────

type maniflexStatusSink struct {
	srv  *maniflex.Server
	meta *maniflex.ModelMeta

	retention time.Duration
	pruneMu   sync.Mutex
	nextPrune time.Time
}

func (s *maniflexStatusSink) Transition(
	ctx context.Context,
	id string,
	from, to jobs.Status,
	info jobs.StatusInfo,
) error {
	db := s.srv.DB()
	if db == nil || s.meta == nil {
		return fmt.Errorf("jobs/maniflex: StatusSink not initialised (DB not set)")
	}

	switch {
	case from == "" && to == jobs.StatusEnqueued:
		// Initial row created when a job enters the queue.
		return s.create(ctx, db, id, to, info)

	case from == jobs.StatusEnqueued && to == jobs.StatusRunning && info.Attempt == 1:
		// Row already exists from enqueue; update it to running.
		// Fall back to create for deployments that call the worker directly
		// without the wrapped queue (status row was never created at enqueue time).
		if err := s.update(ctx, db, id, to, info); err != nil {
			if errors.Is(err, maniflex.ErrNotFound) {
				return s.create(ctx, db, id, to, info)
			}
			return err
		}
		return nil

	default:
		if err := s.update(ctx, db, id, to, info); err != nil {
			return err
		}
	}
	switch to {
	case jobs.StatusSucceeded, jobs.StatusDead, jobs.StatusCancelled:
		s.applyRetention(ctx)
	}
	return nil
}

// rowWriter is what a DBAdapter and a Tx have in common here.
type rowWriter interface {
	Create(ctx context.Context, model *maniflex.ModelMeta, record any) (any, error)
	Update(ctx context.Context, model *maniflex.ModelMeta, id string, record any, present map[string]struct{}) (any, error)
}

func (s *maniflexStatusSink) create(ctx context.Context, db rowWriter, id string, status jobs.Status, info jobs.StatusInfo) error {
	data := map[string]any{
		"id":        id,
		"type":      info.JobType,
		"status":    string(status),
		"actor_id":  info.ActorID,
		"tenant_id": info.TenantID,
		"attempts":  info.Attempt,
	}
	if status == jobs.StatusRunning {
		now := time.Now()
		data["started_at"] = now
	}
	if info.Error != "" {
		data["error"] = info.Error
	}
	rec, _ := maniflex.MapToRecord(s.meta, data)
	_, err := db.Create(ctx, s.meta, rec)
	return err
}

func (s *maniflexStatusSink) update(ctx context.Context, db rowWriter, id string, status jobs.Status, info jobs.StatusInfo) error {
	data := map[string]any{
		"status":   string(status),
		"attempts": info.Attempt,
	}
	if info.Error != "" {
		data["error"] = info.Error
	}
	// Set started_at on the first transition to running (retry attempts keep the original).
	if status == jobs.StatusRunning && info.Attempt == 1 {
		now := time.Now()
		data["started_at"] = now
	}
	if status == jobs.StatusSucceeded || status == jobs.StatusDead ||
		status == jobs.StatusFailed || status == jobs.StatusCancelled {
		now := time.Now()
		data["completed_at"] = now
	}
	if info.Result != nil {
		data["result_url"] = info.Result.URL
		data["result_mime"] = info.Result.Mime
	}
	rec, _ := maniflex.MapToRecord(s.meta, data)
	present := make(map[string]struct{}, len(data))
	for k := range data {
		present[k] = struct{}{}
	}
	_, err := db.Update(ctx, s.meta, id, rec, present)
	return err
}

// ── statusQueue ───────────────────────────────────────────────────────────────
// statusQueue wraps a jobs.Queue and creates a status row for every enqueued job.
// It also proxies Source and Cancellable so callers can pass a single value to
// both the enqueue site and jobs.WorkerConfig.Source.

type statusQueue struct {
	inner jobs.Queue
	sink  *maniflexStatusSink
}

// recordEnqueued creates the initial "enqueued" status row. An error is logged,
// not returned, so a sink misconfiguration never blocks the enqueue path.
func (q *statusQueue) recordEnqueued(ctx context.Context, id string, j jobs.Job) {
	info := jobs.StatusInfo{
		JobType:  j.Type,
		ActorID:  j.ActorID,
		TenantID: j.TenantID,
	}
	var err error
	if tx := maniflex.TxFromContext(ctx); tx != nil {
		err = inSavepoint(ctx, tx, func() error {
			return q.sink.create(ctx, tx, id, jobs.StatusEnqueued, info)
		})
	} else {
		err = q.sink.Transition(ctx, id, "", jobs.StatusEnqueued, info)
	}
	if err != nil {
		logStatusFailure(id, jobs.StatusEnqueued, err)
	}
}

// inSavepoint runs write, which records a status through the caller's transaction,
// where jobs/sql writes the job, so that a rollback takes both. Outside it, a
// rolled-back request left the row describing something that never happened (audit
// JOB-14).
//
// The savepoint keeps a failure to this one statement; on Postgres it would
// otherwise abort the caller's transaction.
func inSavepoint(ctx context.Context, tx maniflex.Tx, write func() error) error {
	exec, ok := tx.(interface {
		ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	})
	if !ok {
		return write()
	}
	if _, err := exec.ExecContext(ctx, `SAVEPOINT maniflex_job_status`); err != nil {
		return err
	}
	err := write()
	if err != nil {
		if _, rbErr := exec.ExecContext(ctx, `ROLLBACK TO SAVEPOINT maniflex_job_status`); rbErr != nil {
			return errors.Join(err, rbErr)
		}
	}
	if _, relErr := exec.ExecContext(ctx, `RELEASE SAVEPOINT maniflex_job_status`); relErr != nil {
		return errors.Join(err, relErr)
	}
	return err
}

func logStatusFailure(id string, to jobs.Status, err error) {
	slog.Default().Warn("jobs/maniflex: recording a job's status failed",
		slog.String("job_id", id), slog.String("status", string(to)), slog.String("error", err.Error()))
}

func (q *statusQueue) Enqueue(ctx context.Context, j jobs.Job) (string, error) {
	id, err := q.inner.Enqueue(ctx, j)
	if err != nil {
		return "", err
	}
	q.recordEnqueued(ctx, id, j)
	return id, nil
}

func (q *statusQueue) EnqueueAt(ctx context.Context, j jobs.Job, at time.Time) (string, error) {
	id, err := q.inner.EnqueueAt(ctx, j, at)
	if err != nil {
		return "", err
	}
	q.recordEnqueued(ctx, id, j)
	return id, nil
}

func (q *statusQueue) EnqueueBatch(ctx context.Context, js []jobs.Job) ([]string, error) {
	ids, err := q.inner.EnqueueBatch(ctx, js)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if i < len(js) {
			q.recordEnqueued(ctx, id, js[i])
		}
	}
	return ids, nil
}

func (q *statusQueue) Close() error { return q.inner.Close() }

// ── Source (required by Worker) ───────────────────────────────────────────────

func (q *statusQueue) src() (jobs.Source, error) {
	s, ok := q.inner.(jobs.Source)
	if !ok {
		return nil, fmt.Errorf("jobs: inner queue does not implement jobs.Source")
	}
	return s, nil
}

func (q *statusQueue) Dequeue(ctx context.Context, n int) ([]jobs.Job, error) {
	s, err := q.src()
	if err != nil {
		return nil, err
	}
	return s.Dequeue(ctx, n)
}

func (q *statusQueue) Ack(ctx context.Context, id string) error {
	s, err := q.src()
	if err != nil {
		return err
	}
	return s.Ack(ctx, id)
}

func (q *statusQueue) Nack(ctx context.Context, id string, jobErr error, delay time.Duration) error {
	s, err := q.src()
	if err != nil {
		return err
	}
	return s.Nack(ctx, id, jobErr, delay)
}

func (q *statusQueue) Dead(ctx context.Context, id string, jobErr error) error {
	s, err := q.src()
	if err != nil {
		return err
	}
	return s.Dead(ctx, id, jobErr)
}

// Cancel implements jobs.Cancellable. Delegates to the inner queue (which must
// implement Cancellable) and then updates the status row to "cancelled".
func (q *statusQueue) Cancel(ctx context.Context, id string) error {
	c, ok := q.inner.(jobs.Cancellable)
	if !ok {
		return fmt.Errorf("jobs: inner queue does not implement jobs.Cancellable")
	}
	if err := c.Cancel(ctx, id); err != nil {
		return err
	}
	// The cancel itself stands, whatever happens to the status row.
	var err error
	if tx := maniflex.TxFromContext(ctx); tx != nil {
		err = inSavepoint(ctx, tx, func() error {
			return q.sink.update(ctx, tx, id, jobs.StatusCancelled, jobs.StatusInfo{})
		})
	} else {
		err = q.sink.Transition(ctx, id, "", jobs.StatusCancelled, jobs.StatusInfo{})
	}
	if err != nil {
		logStatusFailure(id, jobs.StatusCancelled, err)
	}
	return nil
}

// RenewLease implements jobs.LeaseRenewer. A queue without leases has nothing to
// renew, so there it does nothing.
func (q *statusQueue) RenewLease(ctx context.Context, id string, d time.Duration) error {
	if lr, ok := q.inner.(jobs.LeaseRenewer); ok {
		return lr.RenewLease(ctx, id, d)
	}
	return nil
}

func (q *statusQueue) inspector() (jobs.Inspector, error) {
	i, ok := q.inner.(jobs.Inspector)
	if !ok {
		return nil, fmt.Errorf("jobs: inner queue does not implement jobs.Inspector")
	}
	return i, nil
}

// Get implements jobs.Inspector. It fails when the inner queue does not.
func (q *statusQueue) Get(ctx context.Context, id string) (jobs.JobState, error) {
	i, err := q.inspector()
	if err != nil {
		return jobs.JobState{}, err
	}
	return i.Get(ctx, id)
}

// List implements jobs.Inspector. It fails when the inner queue does not.
func (q *statusQueue) List(ctx context.Context, lq jobs.ListQuery) ([]jobs.JobState, error) {
	i, err := q.inspector()
	if err != nil {
		return nil, err
	}
	return i.List(ctx, lq)
}

// ── capability wrappers (see wrapQueue) ───────────────────────────────────────

type blockingStatusQueue struct {
	*statusQueue
}

func (q blockingStatusQueue) DequeueBlocking(ctx context.Context, n int, max time.Duration) ([]jobs.Job, error) {
	return q.inner.(jobs.BlockingSource).DequeueBlocking(ctx, n, max)
}

// requeuer adds jobs.Requeuer. It names its queue rather than embedding it, so
// it can sit beside another wrapper of the same queue.
type requeuer struct{ q *statusQueue }

func (r requeuer) Requeue(ctx context.Context, j jobs.Job, delay time.Duration) error {
	return r.q.inner.(jobs.Requeuer).Requeue(ctx, j, delay)
}

type requeuingStatusQueue struct {
	*statusQueue
	requeuer
}

type blockingRequeuingStatusQueue struct {
	blockingStatusQueue
	requeuer
}

// ── compile-time interface checks ─────────────────────────────────────────────

var (
	_ jobs.Queue          = (*statusQueue)(nil)
	_ jobs.Source         = (*statusQueue)(nil)
	_ jobs.Cancellable    = (*statusQueue)(nil)
	_ Pruner              = (*maniflexStatusSink)(nil)
	_ jobs.LeaseRenewer   = (*statusQueue)(nil)
	_ jobs.Inspector      = (*statusQueue)(nil)
	_ jobs.BlockingSource = (*blockingStatusQueue)(nil)
	_ jobs.Requeuer       = (*requeuingStatusQueue)(nil)
	_ jobs.BlockingSource = (*blockingRequeuingStatusQueue)(nil)
	_ jobs.Requeuer       = (*blockingRequeuingStatusQueue)(nil)
)

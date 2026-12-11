// Package outbox provides a transactional outbox publisher for maniflex events.
//
// Events are durably written to an event_outbox table within the same database
// transaction as the business write, then relayed to a downstream Publisher by
// a background Relayer. This eliminates the dual-write problem: if the business
// transaction rolls back, no event is produced; if the broker is temporarily
// unavailable, the event is retried from the outbox.
//
// Quick start:
//
//	import "github.com/xaleel/maniflex/events/outbox"
//
//	// 1. Create the outbox table (once, at startup or migration time):
//	if err := outbox.Migrate(ctx, rawDB, "sqlite"); err != nil { ... }
//
//	// 2. Wrap the downstream publisher:
//	bus := outbox.Wrap(redisBus, rawDB, "sqlite")
//
//	// 3. Register events.Emit with the outbox bus:
//	server.Pipeline.DB.Register(
//	    events.Emit(bus),
//	    maniflex.ForOperation(maniflex.OpCreate, maniflex.OpUpdate, maniflex.OpDelete),
//	    maniflex.AtPosition(maniflex.After),
//	)
//
//	// 4. Start the relay in a background goroutine:
//	go bus.Relay(outbox.RelayOptions{}).Start(ctx)
package outbox

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/xaleel/maniflex/events"
)

// Migrate creates the event_outbox table if it does not exist.
// driver is "postgres" or "sqlite"; Postgres uses JSONB and TIMESTAMPTZ,
// SQLite uses TEXT and TIMESTAMP.
// Call this once at startup or as part of your schema migrations.
func Migrate(ctx context.Context, db events.SQLExecer, driver string) error {
	payloadType := "TEXT"
	tsType := "TIMESTAMP"
	if driver == "postgres" {
		payloadType = "JSONB"
		tsType = "TIMESTAMPTZ"
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS event_outbox (
			id              TEXT PRIMARY KEY,
			type            TEXT NOT NULL,
			payload         %s NOT NULL,
			created_at      %s NOT NULL,
			shipped_at      %s,
			next_attempt_at %s,
			lease_until     %s,
			lease_id        TEXT,
			attempts        INTEGER NOT NULL DEFAULT 0,
			last_error      TEXT,
			ordering_key    TEXT
		)`, payloadType, tsType, tsType, tsType, tsType))
	if err != nil {
		return err
	}
	// Added separately so an existing table gains the column. Both drivers
	// reject a duplicate ADD COLUMN, and there is no portable IF NOT EXISTS for
	// it on SQLite, so the error is inspected rather than assumed: swallowing
	// every error here would hide a genuine migration failure.
	if _, err := db.ExecContext(ctx,
		`ALTER TABLE event_outbox ADD COLUMN ordering_key TEXT`); err != nil &&
		!isDuplicateColumn(err) {
		return fmt.Errorf("outbox: add ordering_key: %w", err)
	}
	_, err = db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS event_outbox_unshipped
		ON event_outbox (created_at)
		WHERE shipped_at IS NULL`)
	return err
}

// isDuplicateColumn reports whether err is the "column already exists" response
// to an ADD COLUMN, which is the expected outcome on every start after the
// first. Matched on message text because neither driver is imported here and
// both phrase it differently: SQLite says "duplicate column name", Postgres
// "column ... already exists" (SQLSTATE 42701).
func isDuplicateColumn(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate column") ||
		strings.Contains(msg, "already exists")
}

// Bus is a transactional outbox publisher. It writes events to event_outbox
// within the business transaction so they are relayed durably after commit.
//
// Implements events.Publisher and events.TxPublisher.
type Bus struct {
	downstream events.Publisher
	db         querier
	driver     string
}

// querier is satisfied by *sql.DB and any type that exposes ExecContext + QueryContext.
type querier interface {
	events.SQLExecer
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Wrap creates an outbox Bus that durably stores events in db and relays
// them via downstream. driver is "postgres" or "sqlite".
//
// Call Migrate before Wrap.
func Wrap(downstream events.Publisher, db querier, driver string) *Bus {
	return &Bus{downstream: downstream, db: db, driver: driver}
}

// Publish inserts the event into event_outbox outside a transaction.
func (b *Bus) Publish(ctx context.Context, e events.Event) error {
	return b.insert(ctx, b.db, e)
}

// PublishWithExecer inserts the event within an existing database transaction.
// Called automatically by events.Emit when the active Tx implements events.SQLExecer.
func (b *Bus) PublishWithExecer(ctx context.Context, ex events.SQLExecer, e events.Event) error {
	return b.insert(ctx, ex, e)
}

// PublishBatch inserts all events in es into the outbox.
func (b *Bus) PublishBatch(ctx context.Context, es []events.Event) error {
	for _, e := range es {
		if err := b.Publish(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// Close is a no-op; close the underlying *sql.DB through the adapter.
func (b *Bus) Close() error { return nil }

func (b *Bus) insert(ctx context.Context, ex events.SQLExecer, e events.Event) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("outbox: marshal: %w", err)
	}
	q := fmt.Sprintf(
		`INSERT INTO event_outbox (id, type, payload, created_at, ordering_key) VALUES (%s, %s, %s, %s, %s)`,
		b.ph(1), b.ph(2), b.ph(3), b.ph(4), b.ph(5))
	// Subject is the aggregate this event is about ("invoice/abc123") — the same
	// value the Kafka adapter already uses as its partition key. Stored as its
	// own column because RelayOptions.OrderedByKey has to compare it in SQL;
	// digging it out of the JSON payload would need a driver-specific expression.
	// NULL rather than "" when unset, so keyless rows do not all collapse into
	// one implicit bucket and serialise against each other.
	var key any
	if e.Subject != "" {
		key = e.Subject
	}
	if _, err := ex.ExecContext(ctx, q, e.ID, e.Type, string(payload), time.Now().UTC(), key); err != nil {
		return fmt.Errorf("outbox: insert: %w", err)
	}
	return nil
}

func (b *Bus) ph(n int) string {
	if b.driver == "postgres" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// ── Relay ─────────────────────────────────────────────────────────────────────

// RelayOptions configures the Relayer.
type RelayOptions struct {
	// PollInterval is how often the relay checks for unshipped events. Default: 1s.
	PollInterval time.Duration
	// BatchSize is the number of events fetched per poll cycle. Default: 100.
	BatchSize int
	// MaxAttempts is the maximum number of delivery attempts before a row is
	// abandoned (or sent to DLQType). Default: 10.
	MaxAttempts int
	// DLQType is the event Type published after MaxAttempts is exhausted.
	// Empty string disables dead-lettering; the row is marked shipped and dropped.
	DLQType string
	// RetainShipped controls how long successfully shipped rows are kept.
	// Rows with shipped_at older than this duration are deleted periodically.
	// Default: 0 (keep forever). The sweep runs every max(PollInterval×60, 1m).
	RetainShipped time.Duration

	// OrderedByKey preserves per-aggregate ordering: a row is not claimed while
	// an older unshipped row shares its ordering key (the event's Subject).
	// Default: false.
	//
	// Without it, a row that fails delivery has next_attempt_at pushed out by
	// the backoff while later rows keep shipping — so for one aggregate, event 2
	// can reach the broker before the retried event 1, and the older state is
	// applied last (audit EV-10). Ordering is only ever disturbed by a retry;
	// a batch that succeeds is already delivered in created_at order.
	//
	// The trade-off is head-of-line blocking, which is why this is opt-in: while
	// one row for an aggregate is failing, every later row for that aggregate
	// waits with it, up to MaxAttempts and its backoff. Other aggregates are
	// unaffected, and rows with no Subject are never held — they name no
	// aggregate, so there is nothing to order them against.
	OrderedByKey bool
}

// Relayer polls event_outbox and ships unshipped rows to the downstream Publisher.
//
// Failures are reported through slog.Default(): a poll that cannot read the
// table is logged at WARN and the next poll backs off (up to 30s), with one
// ERROR when the backoff reaches its ceiling; a row-state update that fails is
// logged at ERROR with the row id. Nothing is logged for errors caused by ctx
// ending.
type Relayer struct {
	bus  *Bus
	opts RelayOptions
	// pollBackoff paces polls while they fail. Its Min is PollInterval, so a
	// healthy relay polls exactly as often as configured.
	pollBackoff events.ReadBackoff
}

// relayLease is how long a claimed row stays reserved for the relayer that
// claimed it. It is renewed before each row is published, so it only has to
// cover one Publish call, not a whole batch.
const relayLease = 30 * time.Second

// Relay returns a Relayer that pumps unshipped outbox rows to the downstream publisher.
// Call Relayer.Start(ctx) in a background goroutine.
func (b *Bus) Relay(opts RelayOptions) *Relayer {
	if opts.PollInterval == 0 {
		opts.PollInterval = time.Second
	}
	if opts.BatchSize == 0 {
		opts.BatchSize = 100
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 10
	}
	return &Relayer{bus: b, opts: opts, pollBackoff: events.ReadBackoff{Min: opts.PollInterval}}
}

// Start runs the relay loop until ctx is cancelled. Returns ctx.Err() on exit.
func (r *Relayer) Start(ctx context.Context) error {
	var sweepTick <-chan time.Time
	if r.opts.RetainShipped > 0 {
		sweepInterval := r.opts.PollInterval * 60
		if sweepInterval < time.Minute {
			sweepInterval = time.Minute
		}
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		sweepTick = t.C
	}
	bo := r.pollBackoff
	wait := r.opts.PollInterval
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
			wait = r.opts.PollInterval
			// A failed poll must not stop the relay, but it must not be silent
			// either: these errors used to be discarded, so a relay that could
			// not reach its table looked exactly like one with nothing to ship
			// (audit EVT-1).
			if err := r.relay(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				n, d, escalate := bo.Next()
				wait = max(wait, d)
				logPollFailure(n, wait, escalate, err)
				continue
			}
			bo.Reset()
		case <-sweepTick:
			r.runSweep(ctx)
		}
	}
}

// logPollFailure reports a poll that could not claim or read rows. escalate
// is true once per run of failures, when the backoff first reaches its
// ceiling: past that point the failure is an outage, not a blip, and a single
// ERROR says so without turning every later retry into one.
func logPollFailure(attempt int, retryIn time.Duration, escalate bool, err error) {
	attrs := []any{
		slog.Int("attempt", attempt),
		slog.Duration("retry_in", retryIn),
		slog.String("error", err.Error()),
	}
	if escalate {
		slog.Default().Error("outbox: relay failing persistently, outbox is not draining", attrs...)
		return
	}
	slog.Default().Warn("outbox: relay poll failed, retrying", attrs...)
}

// runSweep deletes expired shipped rows and reports a failure. The sweep runs
// at most once a minute, so it needs no backoff of its own.
func (r *Relayer) runSweep(ctx context.Context) {
	if err := r.sweep(ctx); err != nil && ctx.Err() == nil {
		slog.Default().Warn("outbox: sweep of shipped rows failed",
			slog.Duration("retain_shipped", r.opts.RetainShipped),
			slog.String("error", err.Error()))
	}
}

type pending struct {
	id      string
	payload string
	// eventType is the row's own type column. It is the only type information
	// available when the payload does not decode, which is exactly when the
	// dead-letter most needs to say what it was (audit EV-8).
	eventType string
	attempts  int
}

func (r *Relayer) relay(ctx context.Context) error {
	var lbuf [8]byte
	if _, err := io.ReadFull(rand.Reader, lbuf[:]); err != nil {
		return fmt.Errorf("outbox: lease id: %w", err)
	}
	leaseID := fmt.Sprintf("%x", lbuf)
	now := time.Now().UTC()
	leaseUntil := now.Add(relayLease)

	if err := r.claimBatch(ctx, leaseID, leaseUntil, now); err != nil {
		return err
	}

	b := r.bus
	rs, err := b.db.QueryContext(ctx,
		// ORDER BY because claimBatch's own ordering does not survive the
		// UPDATE: Postgres returns the leased rows in heap order, which a
		// retried row has already disturbed.
		fmt.Sprintf(`SELECT id, payload, type, attempts FROM event_outbox WHERE lease_id = %s AND shipped_at IS NULL ORDER BY created_at`, b.ph(1)),
		leaseID)
	if err != nil {
		return err
	}

	var batch []pending
	for rs.Next() {
		var p pending
		if err := rs.Scan(&p.id, &p.payload, &p.eventType, &p.attempts); err != nil {
			rs.Close()
			return err
		}
		batch = append(batch, p)
	}
	rs.Close()

	for _, p := range batch {
		// The claim's lease covers the whole batch, but publishing it is
		// sequential and each Publish may take its own timeout, so a slow
		// broker can outlast the lease mid-batch. Another relayer then claims
		// the rest, and this one used to publish them a second time (audit
		// EVT-11). Renewing per row keeps the lease ahead of the work, and a
		// row whose lease has passed to someone else is left to them.
		mine, err := r.renewLease(ctx, p.id, leaseID)
		if err != nil {
			// The remaining rows keep this lease and are claimed again once
			// it expires.
			return fmt.Errorf("outbox: renew lease: %w", err)
		}
		if !mine {
			continue
		}
		r.processRow(ctx, p)
	}
	return nil
}

// renewLease extends one row's lease before it is published, and reports
// whether the row is still held by leaseID.
func (r *Relayer) renewLease(ctx context.Context, id, leaseID string) (bool, error) {
	b := r.bus
	q := fmt.Sprintf(
		`UPDATE event_outbox SET lease_until = %s WHERE id = %s AND lease_id = %s`,
		b.ph(1), b.ph(2), b.ph(3))
	res, err := b.db.ExecContext(ctx, q, time.Now().UTC().Add(relayLease), id, leaseID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		// A driver that cannot count affected rows cannot tell us the row
		// was taken. Publishing anyway is what the relay did before leases
		// were renewed, which beats never publishing at all.
		return true, nil
	}
	return n > 0, nil
}

// claimBatch atomically assigns lease_id / lease_until to the next eligible batch.
// Postgres uses FOR UPDATE SKIP LOCKED; SQLite relies on its serialised writes.
func (r *Relayer) claimBatch(ctx context.Context, leaseID string, leaseUntil, now time.Time) error {
	b := r.bus
	var q string
	var args []any
	if b.driver == "postgres" {
		q = `
			WITH claimed AS (
				SELECT id FROM event_outbox o
				WHERE shipped_at IS NULL
				  AND (lease_until IS NULL OR lease_until < $1)
				  AND (next_attempt_at IS NULL OR next_attempt_at <= $2)
				  AND attempts < $3` + r.orderGuard("o") + `
				ORDER BY created_at
				LIMIT $4
				FOR UPDATE SKIP LOCKED
			)
			UPDATE event_outbox SET lease_until = $5, lease_id = $6
			WHERE id IN (SELECT id FROM claimed)`
		args = []any{now, now, r.opts.MaxAttempts, r.opts.BatchSize, leaseUntil, leaseID}
	} else {
		q = `UPDATE event_outbox SET lease_until = ?, lease_id = ?
			WHERE id IN (
				SELECT id FROM event_outbox o
				WHERE shipped_at IS NULL
				  AND (lease_until IS NULL OR lease_until < ?)
				  AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
				  AND attempts < ?` + r.orderGuard("o") + `
				ORDER BY created_at LIMIT ?
			)`
		args = []any{leaseUntil, leaseID, now, now, r.opts.MaxAttempts, r.opts.BatchSize}
	}
	_, err := b.db.ExecContext(ctx, q, args...)
	return err
}

// orderGuard returns the predicate that holds a row back while an older
// unshipped row shares its ordering key, or "" when OrderedByKey is off.
//
// It carries no placeholders, so it can be spliced into either driver's query
// without disturbing their different numbering — the alias is the only thing
// that varies. The subquery is correlated on ordering_key and created_at, so a
// row waits only behind its own aggregate's backlog.
//
// Rows with no Subject name no aggregate and are never held. The explicit
// `ordering_key IS NULL` arm is **redundant** — SQL's NULL = NULL is NULL, so
// the correlated comparison can never match for a keyless row and NOT EXISTS is
// already satisfied. Removing it passes every test. It is kept because relying
// on three-valued logic to produce the right answer, silently, is how the next
// person introduces a bug here; the tests cannot tell the difference, so this
// comment is the only thing recording that.
func (r *Relayer) orderGuard(alias string) string {
	if !r.opts.OrderedByKey {
		return ""
	}
	return `
			  AND (` + alias + `.ordering_key IS NULL OR NOT EXISTS (
				SELECT 1 FROM event_outbox older
				WHERE older.ordering_key = ` + alias + `.ordering_key
				  AND older.shipped_at IS NULL
				  AND older.created_at < ` + alias + `.created_at
			  ))`
}

// processRow delivers one pending row to the downstream publisher and updates
// the outbox row accordingly. On exhaustion it routes to the DLQ if configured.
func (r *Relayer) processRow(ctx context.Context, p pending) {
	var e events.Event
	if err := json.Unmarshal([]byte(p.payload), &e); err != nil {
		r.handlePoison(ctx, p, err)
		return
	}
	if err := r.bus.downstream.Publish(ctx, e); err != nil {
		r.markError(ctx, p.id, err.Error(), p.attempts)
		if p.attempts+1 >= r.opts.MaxAttempts {
			r.finishExhausted(ctx, p, e)
		}
		return
	}
	r.markShipped(ctx, p.id)
}

// finishExhausted closes out a row that has run out of delivery attempts.
//
// The row is discarded only once its event is somewhere else — in the DLQ, or
// nowhere by explicit configuration. It used to be marked shipped
// unconditionally, right after a routeToDLQ whose result nobody looked at; and
// because the DLQ rides the same broker that just failed MaxAttempts times, "the
// dead-letter failed too" is not an edge case but the ordinary shape of an
// outage. The event was then swept away with no record anywhere, which is the
// one thing an outbox exists to prevent (audit EV-9).
func (r *Relayer) finishExhausted(ctx context.Context, p pending, e events.Event) {
	if r.routeToDLQ(ctx, e) {
		r.markShipped(ctx, p.id)
		return
	}
	// The dead-letter did not land. Hold the row and retry the whole cycle —
	// delivery first, then the dead-letter — on a later poll.
	r.holdForRetry(ctx, p.id, "dead-letter publish failed; row retained for retry")
}

// holdForRetry keeps an exhausted row eligible for a future poll.
//
// claimBatch selects on "attempts < MaxAttempts", so a row sitting at the cap is
// never picked up again. Leaving it merely unshipped would therefore be no
// better than dropping it: unshipped, unretried, unswept and invisible — the
// EV-8 poison-row shape arriving by a different route. Winding attempts back to
// one below the cap keeps it claimable, so the next poll retries delivery and,
// if that fails again, the dead-letter with it.
func (r *Relayer) holdForRetry(ctx context.Context, id, reason string) {
	b := r.bus
	hold := r.opts.MaxAttempts - 1
	if hold < 0 {
		hold = 0
	}
	next := time.Now().UTC().Add(relayBackoff(r.opts.MaxAttempts))
	q := fmt.Sprintf(
		`UPDATE event_outbox SET attempts = %s, last_error = %s, next_attempt_at = %s, lease_until = NULL, lease_id = NULL WHERE id = %s`,
		b.ph(1), b.ph(2), b.ph(3), b.ph(4))
	r.writeRow(ctx, id, "could not hold exhausted row for retry; it may stay unshipped and never be claimed again",
		q, hold, reason, next, id)
}

// handlePoison resolves a row whose payload will not decode.
//
// Decoding is deterministic over fixed bytes, so this failure is terminal: a
// retry runs the same parse over the same payload and fails identically. The old
// code called markError anyway, which walked the row up to MaxAttempts and then
// left it in a state claimBatch filters out ("attempts < MaxAttempts") and sweep
// ignores ("shipped_at IS NOT NULL") — never delivered, never dead-lettered,
// never deleted, one such row accumulating per malformed payload (audit EV-8).
//
// It is dead-lettered and then marked shipped, the same terminal treatment the
// publish-exhaustion path already applies. shipped_at here means "resolved", not
// "delivered"; last_error records which it was.
func (r *Relayer) handlePoison(ctx context.Context, p pending, decodeErr error) {
	slog.Default().Error("outbox: payload could not be decoded, dead-lettering row",
		slog.String("row_id", p.id),
		slog.String("type", p.eventType),
		slog.Bool("dlq_configured", r.opts.DLQType != ""),
		slog.String("error", decodeErr.Error()))

	// Synthesised from the row's own columns: the payload did not parse, so
	// there is no Event to copy provenance from. The raw bytes ride along as
	// Data because they are the only remaining evidence of what was written,
	// and DataType says plainly that they are not to be trusted as JSON.
	landed := r.routeToDLQ(ctx, events.Event{
		ID:       p.id,
		Type:     p.eventType,
		DataType: "application/octet-stream",
		Data:     json.RawMessage(strconv.Quote(p.payload)),
	})
	if !landed {
		// Same rule as finishExhausted: the row is discarded only once its
		// contents are somewhere else. The payload will never decode, so there
		// is nothing to retry but the dead-letter itself — and holding the row
		// is what makes that retry possible (audit EV-9).
		r.holdForRetry(ctx, p.id,
			"undecodable payload and dead-letter publish failed; row retained for retry")
		return
	}

	// Recorded before the row is closed out, so an operator reading the table
	// sees why it was resolved rather than an unexplained shipped row.
	r.markLastError(ctx, p.id, "undecodable payload: "+decodeErr.Error())
	r.markShipped(ctx, p.id)
}

// markLastError records why a row was resolved without touching attempts or
// scheduling a retry — markError does both, which is wrong for a terminal
// failure: the attempt count would imply a retry that is never coming.
func (r *Relayer) markLastError(ctx context.Context, id, errMsg string) {
	b := r.bus
	q := fmt.Sprintf(`UPDATE event_outbox SET last_error = %s WHERE id = %s`, b.ph(1), b.ph(2))
	r.writeRow(ctx, id, "could not record why the row was resolved", q, errMsg, id)
}

// routeToDLQ re-publishes an event that exhausted its delivery attempts under
// the configured dead-letter type, carrying the original headers plus enough
// provenance to trace it back.
//
// Deliberately the same payload contract as events.DeliverWithRetry, which this
// used to diverge from in two ways (audit 11D.10). It stamped original_type but
// not original_id, so a dead-letter could not be tied to the event it came from;
// and it reused the original ID, which is worse — the original was already
// published under that ID, so any downstream deduper treats the dead-letter as a
// duplicate and drops it. The failure would then be dead-lettered into nothing,
// which is the one outcome a DLQ exists to prevent.
//
// It reports whether the event is now somewhere the caller no longer has to
// hold it. With no DLQ configured that is true by configuration — DLQType's
// godoc says dead-lettering is disabled and the row dropped — and a caller that
// treated the opt-out as a failure would retain every exhausted row forever.
// A publish that fails returns false, so the caller keeps the row (audit EV-9).
func (r *Relayer) routeToDLQ(ctx context.Context, e events.Event) bool {
	if r.opts.DLQType == "" {
		return true
	}
	dlq := e
	dlq.ID = events.NewID() // fresh ID so downstream dedupers see a new event
	dlq.Type = r.opts.DLQType
	newHeaders := make(map[string]string, len(e.Headers)+2)
	maps.Copy(newHeaders, e.Headers)
	newHeaders["original_type"] = e.Type
	newHeaders["original_id"] = e.ID
	dlq.Headers = newHeaders
	if err := r.bus.downstream.Publish(ctx, dlq); err != nil {
		// Logged at WARN, not ERROR: the event is not lost any more. The caller
		// keeps the row and retries, so this is an outage in progress rather
		// than a final outcome — which is what it used to be, when the row was
		// marked shipped immediately after.
		slog.Default().Warn("outbox: DLQ publish failed, row retained for retry",
			slog.String("dlq_type", r.opts.DLQType),
			slog.String("original_type", e.Type),
			slog.String("original_id", e.ID),
			slog.String("error", err.Error()))
		return false
	}
	return true
}

func (r *Relayer) markShipped(ctx context.Context, id string) {
	b := r.bus
	q := fmt.Sprintf(`UPDATE event_outbox SET shipped_at = %s, lease_until = NULL, lease_id = NULL WHERE id = %s`, b.ph(1), b.ph(2))
	r.writeRow(ctx, id, "could not mark row shipped; it will be relayed again when its lease expires",
		q, time.Now().UTC(), id)
}

func (r *Relayer) markError(ctx context.Context, id, errMsg string, attempts int) {
	b := r.bus
	next := time.Now().UTC().Add(relayBackoff(attempts + 1))
	q := fmt.Sprintf(
		`UPDATE event_outbox SET attempts = attempts + 1, last_error = %s, next_attempt_at = %s, lease_until = NULL, lease_id = NULL WHERE id = %s`,
		b.ph(1), b.ph(2), b.ph(3))
	r.writeRow(ctx, id, "could not record failed delivery attempt; the row will be retried when its lease expires",
		q, errMsg, next, id)
}

// writeRow runs one row-state UPDATE. Its result used to be discarded, so a
// relay whose writes were failing (a revoked grant, a read-only replica) re-sent
// every event each time its lease expired without a word (audit EVT-1).
// problem says what went wrong and what it means for the row.
func (r *Relayer) writeRow(ctx context.Context, id, problem, q string, args ...any) {
	if _, err := r.bus.db.ExecContext(ctx, q, args...); err != nil && ctx.Err() == nil {
		slog.Default().Error("outbox: "+problem,
			slog.String("row_id", id),
			slog.String("error", err.Error()))
	}
}

func (r *Relayer) sweep(ctx context.Context) error {
	b := r.bus
	cutoff := time.Now().UTC().Add(-r.opts.RetainShipped)
	q := fmt.Sprintf(`DELETE FROM event_outbox WHERE shipped_at IS NOT NULL AND shipped_at < %s`, b.ph(1))
	_, err := b.db.ExecContext(ctx, q, cutoff)
	return err
}

// relayBackoff returns an exponential back-off duration capped at 10 minutes.
// attempt is 1-based (first failure → attempt=1 → 1 s, second → 2 s, …).
//
// It doubles in a loop that stops at the cap rather than shifting by attempt:
// the shift overflowed int64 at attempt 35 and produced a negative delay, which
// scheduled the retry in the past (audit EVT-11).
func relayBackoff(attempt int) time.Duration {
	const maxBackoff = 10 * time.Minute
	d := time.Second
	for i := 1; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// Package redis provides a Redis Streams job queue adapter for maniflex jobs.
//
// Jobs are published to a Redis Stream (XADD). A consumer group (XREADGROUP)
// ensures at-least-once delivery across multiple workers. Delayed jobs land
// in a sorted set and are moved to the stream by a background promoter
// goroutine.
//
// This adapter does not provide transactional outbox semantics — enqueues are
// best-effort after the surrounding business write. Use jobs/sql when
// atomic outbox guarantees are required.
//
// Requires Redis 6.2+: lease reclaim uses XAUTOCLAIM. See the minimum versions
// in docs/src/reference/compatibility.md, which states one floor for every
// Redis-backed module.
package redis

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/xaleel/maniflex/jobs"
)

const (
	defaultStream         = "maniflex:jobs"
	defaultGroup          = "workers"
	defaultBlockDuration  = 200 * time.Millisecond
	delayedSetSuffix      = ":delayed"
	deadStreamSuffix      = ":dead"
	deadStreamMaxLen      = 10_000 // undecodable entries kept, approximately
	promoterInterval      = 500 * time.Millisecond
	promoteBatch          = 100 // max delayed members promoted per tick
	defaultReclaimMinIdle = 5 * time.Minute
)

type pendingEntry struct {
	msgID string
	job   jobs.Job
}

// Queue is both a jobs.Queue (producer) and a jobs.Source (consumer).
type Queue struct {
	client         *goredis.Client
	ops            streamOps
	promoter       promoteOps
	stream         string
	delayed        string // ZSET key for delayed jobs
	group          string
	consumerID     string
	reclaimMinIdle time.Duration

	maxLen   int64 // see Options.MaxLen
	trimMu   sync.Mutex
	nextTrim time.Time

	// pending maps job.ID → pendingEntry so Ack/Nack/RenewLease can address the
	// stream message. It is per-process and lost on crash — which is exactly why
	// recovery cannot rely on it, and the reclaimer works off the Redis PEL.
	pendingMu sync.Mutex
	pending   map[string]pendingEntry

	failuresMu sync.Mutex
	failures   map[string]time.Time // when each kind was last logged

	promoterOnce sync.Once
	promoterStop chan struct{}
}

// Options configures the Redis Queue.
type Options struct {
	// Stream is the Redis stream key. Default: "maniflex:jobs".
	Stream string
	// Group is the consumer group name. Default: "workers".
	Group string
	// ConsumerID uniquely identifies this worker within the group. Default:
	// "maniflex-{hostname}-{pid}". It MUST be unique per running worker: two
	// workers sharing a ConsumerID are one consumer to Redis, sharing a single
	// pending list, which defeats per-worker crash recovery. Set it explicitly
	// to a stable per-worker value in production if you want a crashed worker to
	// reclaim its own pending entries by name on restart; otherwise another
	// worker's reclaimer recovers them regardless.
	ConsumerID string
	// ReclaimMinIdle is how long a delivered-but-unacknowledged message must sit
	// idle before another worker may reclaim it. Default: 5m.
	//
	// It is a crash-detection window, not a job-duration limit: a live worker
	// renews its hold every LeaseRenew (via RenewLease), so a job running longer
	// than this is not reclaimed. Only a worker that has stopped renewing — one
	// that crashed or hung — lets its jobs age past the threshold.
	ReclaimMinIdle time.Duration
	// MaxLen is about how many entries to keep on the stream. Default: 0, which
	// keeps all of them. An entry stays on a Redis stream after its job is done, so
	// without a limit the stream grows for ever.
	//
	// Only finished jobs are removed. One that is waiting or running is kept even
	// if the stream is longer than MaxLen, and so is everything after it. Every
	// consumer group on the stream counts, so a group nobody reads any more holds
	// trimming back until it is deleted (XGROUP DESTROY).
	MaxLen int64
}

// New creates a Queue backed by client. Call EnsureGroup before using it as a Source.
func New(client *goredis.Client, opts Options) *Queue {
	if opts.Stream == "" {
		opts.Stream = defaultStream
	}
	if opts.Group == "" {
		opts.Group = defaultGroup
	}
	if opts.ConsumerID == "" {
		opts.ConsumerID = defaultConsumerName()
	}
	if opts.ReclaimMinIdle <= 0 {
		opts.ReclaimMinIdle = defaultReclaimMinIdle
	}
	return &Queue{
		client:         client,
		ops:            redisStreamOps{client: client},
		promoter:       redisPromoteOps{client: client},
		stream:         opts.Stream,
		delayed:        opts.Stream + delayedSetSuffix,
		group:          opts.Group,
		consumerID:     opts.ConsumerID,
		reclaimMinIdle: opts.ReclaimMinIdle,
		maxLen:         opts.MaxLen,
		pending:        make(map[string]pendingEntry),
		promoterStop:   make(chan struct{}),
	}
}

// defaultConsumerName identifies this process uniquely within the group. A pod
// keeps its hostname across container restarts, so a restarted worker reclaims
// its own pending entries by name; the pid disambiguates multiple workers in
// one host. Redis never removes consumers from a group, so a name that changes
// every start slowly accretes empty consumer entries — set Options.ConsumerID
// to a stable per-worker value to avoid that.
func defaultConsumerName() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("maniflex-%s-%d", host, os.Getpid())
}

// EnsureGroup creates the consumer group on the stream (MKSTREAM). Safe to
// call repeatedly; BUSYGROUP errors are silenced.
func (q *Queue) EnsureGroup(ctx context.Context) error {
	if err := q.ops.EnsureGroup(ctx, q.stream, q.group); err != nil {
		return fmt.Errorf("jobs/redis: EnsureGroup: %w", err)
	}
	return nil
}

// StartPromoter launches a background goroutine that moves due delayed jobs
// from the sorted set to the stream. Call once after EnsureGroup.
func (q *Queue) StartPromoter(ctx context.Context) {
	q.promoterOnce.Do(func() {
		go q.promoteLoop(ctx)
	})
}

// Close stops the promoter goroutine.
func (q *Queue) Close() error {
	select {
	case <-q.promoterStop:
	default:
		close(q.promoterStop)
	}
	return nil
}

// ── Queue (producer) ──────────────────────────────────────────────────────────

func (q *Queue) Enqueue(ctx context.Context, j jobs.Job) (string, error) {
	return q.enqueueAt(ctx, j, time.Time{})
}

func (q *Queue) EnqueueAt(ctx context.Context, j jobs.Job, at time.Time) (string, error) {
	return q.enqueueAt(ctx, j, at)
}

func (q *Queue) EnqueueBatch(ctx context.Context, js []jobs.Job) ([]string, error) {
	// Checked up front so that a job that can never be stored does not leave the
	// ones before it enqueued.
	for _, j := range js {
		if _, err := storableBackoff(j.Backoff); err != nil {
			return nil, err
		}
	}
	ids := make([]string, len(js))
	for i, j := range js {
		id, err := q.Enqueue(ctx, j)
		if err != nil {
			return ids, err
		}
		ids[i] = id
	}
	return ids, nil
}

// encodeJob fills in the defaults of j and returns its stored form, which
// decodeJob reads.
func encodeJob(j *jobs.Job) (string, error) {
	if j.ID == "" {
		j.ID = newID()
	}
	if j.MaxRetry == 0 {
		j.MaxRetry = 3
	}
	backoff, err := storableBackoff(j.Backoff)
	if err != nil {
		return "", err
	}
	j.Backoff = backoff
	data, err := json.Marshal(*j)
	if err != nil {
		return "", fmt.Errorf("jobs/redis: marshal: %w", err)
	}
	return string(data), nil
}

func (q *Queue) enqueueAt(ctx context.Context, j jobs.Job, at time.Time) (string, error) {
	data, err := encodeJob(&j)
	if err != nil {
		return "", err
	}

	// Delayed: push to ZSET with Unix-milli score.
	if !at.IsZero() && at.After(time.Now()) {
		if err := q.client.ZAdd(ctx, q.delayed, goredis.Z{
			Score:  float64(at.UnixMilli()),
			Member: data,
		}).Err(); err != nil {
			return "", fmt.Errorf("jobs/redis: zadd delayed: %w", err)
		}
		return j.ID, nil
	}

	// Immediate: XADD to the stream.
	if err := q.client.XAdd(ctx, &goredis.XAddArgs{
		Stream: q.stream,
		ID:     "*",
		Values: map[string]any{"job": data},
	}).Err(); err != nil {
		return "", fmt.Errorf("jobs/redis: xadd: %w", err)
	}
	return j.ID, nil
}

// ── Source (consumer) ─────────────────────────────────────────────────────────

// Dequeue claims up to n jobs. It first reclaims messages abandoned by a
// crashed worker, then reads new ones; either way it blocks at most ~200ms
// when idle.
//
// Before this, Dequeue read only with XREADGROUP ">", which returns solely
// never-delivered messages. A worker that died after delivery but before
// Ack/Nack left its message in the group's pending entries list (PEL), where
// nothing ever redelivered it — the job was lost while the queue looked
// healthy, and the in-memory pending map that Ack/Nack relies on had been lost
// with the process (audit JB-3). The reclaim step recovers those via
// XAUTOCLAIM once they have been idle past ReclaimMinIdle.
func (q *Queue) Dequeue(ctx context.Context, n int) ([]jobs.Job, error) {
	q.applyMaxLen(ctx)

	// Reclaim first, so a crashed worker's backlog drains ahead of new work.
	// A reclaim error is not fatal to the call: fall through and still service
	// new messages rather than stalling the whole queue on a transient hiccup.
	if reclaimed := q.reclaim(ctx, n); len(reclaimed) > 0 {
		return reclaimed, nil
	}

	streams, err := q.ops.ReadGroup(ctx, q.stream, q.group, q.consumerID, int64(n), defaultBlockDuration)
	if err != nil && isNoGroup(err) {
		if err := q.restoreGroup(ctx); err != nil {
			return nil, err
		}
		streams, err = q.ops.ReadGroup(ctx, q.stream, q.group, q.consumerID, int64(n), defaultBlockDuration)
	}
	if err != nil {
		if err == goredis.Nil || ctx.Err() != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("jobs/redis: xreadgroup: %w", err)
	}

	var out []jobs.Job
	for _, s := range streams {
		out = append(out, q.collect(ctx, s.Messages, nil)...)
	}
	return out, nil
}

// reclaim takes up to n messages that have been pending longer than
// ReclaimMinIdle and returns them as jobs, tracked for Ack/Nack exactly like a
// fresh delivery. Starting the scan from "0-0" each call is deliberate: a
// reclaimed message's idle clock resets to now, so it falls out of the next
// scan's window without a persisted cursor.
func (q *Queue) reclaim(ctx context.Context, n int) []jobs.Job {
	msgs, _, err := q.ops.AutoClaim(ctx, q.stream, q.group, q.consumerID, q.reclaimMinIdle, "0-0", int64(n))
	if err != nil {
		// The next Dequeue tries again. A missing group is dealt with by the read.
		if !isNoGroup(err) {
			q.logFailure(ctx, "reclaiming jobs of crashed workers failed", err)
		}
		return nil
	}
	if len(msgs) == 0 {
		return nil
	}
	return q.collect(ctx, msgs, q.deliveries(ctx, msgs))
}

// deliveries returns how many times each reclaimed message has been delivered,
// this time included. Redis keeps the count per pending entry; claiming raises
// it and renewing a lease does not. The entry itself never changes, so without
// this every reclaim looked like the first delivery, and a job that crashed its
// worker was handed out for ever instead of reaching MaxRetry (audit JOB-3).
//
// If the counts cannot be read, a reclaimed message was still delivered at
// least once before.
func (q *Queue) deliveries(ctx context.Context, msgs []goredis.XMessage) map[string]int {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	counts, err := q.ops.DeliveryCounts(ctx, q.stream, q.group, ids)
	if err != nil {
		slog.Default().Warn("jobs/redis: reading delivery counts failed, assuming one earlier delivery",
			slog.String("stream", q.stream), slog.String("error", err.Error()))
	}
	out := make(map[string]int, len(ids))
	for _, id := range ids {
		out[id] = max(int(counts[id]), 2)
	}
	return out
}

// decodeJob reads a stored job. Backoff is an interface, which JSON writes but
// cannot read back, so it is shadowed and rebuilt here.
func decodeJob(raw string) (jobs.Job, error) {
	var stored struct {
		jobs.Job
		Backoff json.RawMessage
	}
	if raw == "" {
		return jobs.Job{}, errors.New(`the entry has no "job" field`)
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return jobs.Job{}, err
	}
	stored.Job.Backoff = decodeBackoff(stored.Backoff)
	return stored.Job, nil
}

// quarantine moves an entry that must not be handed out to the dead stream: one
// that will not decode, since a retry would read the same bytes and fail the
// same way, or one that has used up its attempts by crashing its workers. It is
// acked only once the copy is stored; otherwise it stays pending and a later
// reclaim tries again.
func (q *Queue) quarantine(ctx context.Context, msg goredis.XMessage, raw string, reason error) {
	log := slog.Default().With(slog.String("stream", q.stream), slog.String("message_id", msg.ID),
		slog.String("error", reason.Error()))
	dead := q.stream + deadStreamSuffix
	if err := q.ops.AddDead(ctx, dead, map[string]any{
		"job": raw, "error": reason.Error(), "message_id": msg.ID,
	}); err != nil {
		log.Error("jobs/redis: moving an entry that cannot run to the dead stream failed",
			slog.String("dead_stream", dead), slog.String("move_error", err.Error()))
		return
	}
	log.Error("jobs/redis: entry cannot run, moved to the dead stream", slog.String("dead_stream", dead))
	_ = q.ops.Ack(ctx, q.stream, q.group, msg.ID)
}

// collect turns claimed stream messages into jobs, quarantining any that will
// not decode, and records each in the pending map so Ack/Nack/RenewLease can
// address it. deliveries holds the delivery count of each reclaimed message; one
// it does not hold was delivered for the first time.
func (q *Queue) collect(ctx context.Context, msgs []goredis.XMessage, deliveries map[string]int) []jobs.Job {
	var out []jobs.Job
	for _, msg := range msgs {
		raw, _ := msg.Values["job"].(string)
		j, err := decodeJob(raw)
		if err != nil {
			q.quarantine(ctx, msg, raw, err)
			continue
		}
		spent := j.Attempts + max(deliveries[msg.ID], 1) - 1
		if limit := jobs.MaxRetryFor(j); spent >= limit && deliveries[msg.ID] > 1 {
			// Its last worker died running it and never got to dead-letter it, and
			// the next one would probably die too. jobs/sql does the same.
			q.quarantine(ctx, msg, raw, fmt.Errorf(
				"no worker finished the job in %d attempts (MaxRetry %d): each crashed or stopped renewing", spent, limit))
			continue
		}
		j.Attempts = spent + 1
		q.pendingMu.Lock()
		q.pending[j.ID] = pendingEntry{msgID: msg.ID, job: j}
		q.pendingMu.Unlock()
		out = append(out, j)
	}
	return out
}

// RenewLease resets the idle clock on the running job's stream message, so a
// long-running job is not mistaken for one abandoned by a crashed worker and
// reclaimed out from under its live handler. The worker calls it periodically
// (WorkerConfig.LeaseRenew) for any Source implementing jobs.LeaseRenewer.
//
// d is ignored: a Redis stream has no per-message lease duration, only an idle
// clock, and reclaim eligibility is governed by ReclaimMinIdle. Renewing simply
// resets that clock to zero.
func (q *Queue) RenewLease(ctx context.Context, id string, _ time.Duration) error {
	e, ok, err := q.held(ctx, id)
	if err != nil {
		return err
	}
	if !ok || e.msgID == "" {
		return nil
	}
	if _, err := q.ops.Claim(ctx, q.stream, q.group, q.consumerID, []string{e.msgID}); err != nil {
		return fmt.Errorf("jobs/redis: renew lease: %w", err)
	}
	return nil
}

// held returns this worker's record of the message that delivered job id. It fails
// if ctx names another attempt than the one recorded: the worker lost the job and
// has since reclaimed or finished it, so the call comes from a run that is over.
func (q *Queue) held(ctx context.Context, id string) (e pendingEntry, ok bool, err error) {
	q.pendingMu.Lock()
	e, ok = q.pending[id]
	q.pendingMu.Unlock()
	if n, named := jobs.AttemptFromContext(ctx); named && (!ok || e.job.Attempts != n) {
		return e, ok, fmt.Errorf("jobs/redis: attempt %d of job %s is over, so it was left alone; "+
			"the job was reclaimed and may be running again", n, id)
	}
	return e, ok, nil
}

func (q *Queue) Ack(ctx context.Context, id string) error {
	return q.xack(ctx, id)
}

// Nack puts the job back to run again after delay and releases the message that
// delivered it, in one step.
func (q *Queue) Nack(ctx context.Context, id string, jobErr error, delay time.Duration) error {
	e, ok, err := q.held(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := q.giveBack(ctx, e.msgID, e.job, delay); err != nil {
		return fmt.Errorf("jobs/redis: nack: %w", err)
	}
	return nil
}

// giveBack stores j to run after delay and acks msgID, the message this worker
// received it in. One script does both and acks last, so a failure leaves the
// message pending for a later reclaim. Acking first, in a round trip of its own,
// lost the job when the second one failed (audit JOB-4).
func (q *Queue) giveBack(ctx context.Context, msgID string, j jobs.Job, delay time.Duration) error {
	data, err := encodeJob(&j)
	if err != nil {
		return err
	}
	var due int64
	if delay > 0 {
		due = time.Now().Add(delay).UnixMilli()
	}
	held, err := q.ops.GiveBack(ctx, q.stream, q.delayed, q.group, q.consumerID, msgID, data, due)
	if err != nil {
		return err // still tracked, so the caller can try again
	}
	q.pendingMu.Lock()
	if q.pending[j.ID].msgID == msgID {
		delete(q.pending, j.ID)
	}
	q.pendingMu.Unlock()
	if !held {
		return fmt.Errorf("job %s is no longer held by this worker, so it was not put back", j.ID)
	}
	return nil
}

func (q *Queue) Dead(ctx context.Context, id string, jobErr error) error {
	return q.xack(ctx, id)
}

// Requeue returns j to the queue without spending a retry attempt: it stores j
// (with the Worker's header changes) to run again after delay and acks the
// message that delivered it. Unlike Nack it does not carry retry semantics — the
// Worker uses it for a job of a type this worker cannot handle, so another can
// (audit JB-4/JB-9). j.Attempts is stored as given; the next Dequeue increments
// it, so an unhandled round-trip leaves the effective attempt count unchanged.
func (q *Queue) Requeue(ctx context.Context, j jobs.Job, delay time.Duration) error {
	e, ok, err := q.held(ctx, j.ID)
	if err != nil {
		return err
	}
	if ok && e.msgID != "" {
		err = q.giveBack(ctx, e.msgID, j, delay)
	} else {
		_, err = q.EnqueueAt(ctx, j, time.Now().Add(delay))
	}
	if err != nil {
		return fmt.Errorf("jobs/redis: requeue: %w", err)
	}
	return nil
}

func (q *Queue) xack(ctx context.Context, jobID string) error {
	e, ok, err := q.held(ctx, jobID)
	if err != nil {
		return err
	}
	q.pendingMu.Lock()
	delete(q.pending, jobID)
	q.pendingMu.Unlock()
	if !ok || e.msgID == "" {
		return nil
	}
	return q.ops.Ack(ctx, q.stream, q.group, e.msgID)
}

// ── promoter ──────────────────────────────────────────────────────────────────

func (q *Queue) promoteLoop(ctx context.Context) {
	ticker := time.NewTicker(promoterInterval)
	defer ticker.Stop()
	for {
		select {
		case <-q.promoterStop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			q.promoteDue(ctx)
		}
	}
}

func (q *Queue) promoteDue(ctx context.Context) {
	// The move is atomic server-side (see promoteOps), so a failure cannot half-move
	// a job: the due members stay in the delayed set for the next tick.
	if _, err := q.promoter.PromoteDue(ctx, q.delayed, q.stream, time.Now().UnixMilli(), promoteBatch); err != nil {
		q.logFailure(ctx, "moving due delayed jobs to the stream failed, they are not running", err)
	}
}

// restoreGroup creates the consumer group a read found missing: EnsureGroup was
// not called, or the stream was deleted or lost in a failover. The group starts at
// the beginning of the stream, so it gets the jobs enqueued in the meantime.
func (q *Queue) restoreGroup(ctx context.Context) error {
	if err := q.EnsureGroup(ctx); err != nil {
		return err
	}
	slog.Default().Warn("jobs/redis: the consumer group was missing and has been created",
		slog.String("stream", q.stream), slog.String("group", q.group))
	return nil
}

// failureLogInterval is how often one kind of background failure is logged.
const failureLogInterval = time.Minute

// logFailure logs a failure that the caller retries by itself on its next tick or
// poll. It used to be discarded, so a permission or wrong-type error stopped jobs
// for good while the queue looked idle (audit JOB-13).
func (q *Queue) logFailure(ctx context.Context, what string, err error) {
	if ctx.Err() != nil {
		return // shutting down
	}
	q.failuresMu.Lock()
	last, seen := q.failures[what]
	due := !seen || time.Since(last) >= failureLogInterval
	if due {
		if q.failures == nil {
			q.failures = map[string]time.Time{}
		}
		q.failures[what] = time.Now()
	}
	q.failuresMu.Unlock()
	if due {
		slog.Default().Warn("jobs/redis: "+what,
			slog.String("stream", q.stream), slog.String("error", err.Error()))
	}
}

// ── helpers ───────────────────────────────────────────────────────────────────

func isNoGroup(err error) bool {
	s := err.Error()
	return len(s) >= 7 && s[:7] == "NOGROUP"
}

func newID() string {
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%013x%x", time.Now().UnixMilli(), rnd)
}

// Compile-time interface checks.
var (
	_ jobs.Queue        = (*Queue)(nil)
	_ jobs.Source       = (*Queue)(nil)
	_ jobs.LeaseRenewer = (*Queue)(nil)
	_ jobs.Requeuer     = (*Queue)(nil)
)

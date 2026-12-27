package redis

// Audit JB-3: the Redis job queue read only with XREADGROUP ">", which returns
// solely never-delivered messages. A worker that died after delivery but before
// Ack/Nack left its message in the group's pending entries list (PEL). Nothing
// ran XPENDING or XAUTOCLAIM, so that job was never redelivered — lost while the
// queue looked healthy — and the in-memory pending map Ack/Nack depends on had
// died with the process too.
//
// The fix reclaims PEL entries idle past ReclaimMinIdle via XAUTOCLAIM, folded
// into Dequeue so it fits the pull-based Source model; a live worker resets a
// running job's idle clock through RenewLease so its own long jobs are never
// reclaimed. There is no Redis server here, so the consumer path runs against a
// fake behind the streamOps seam (as events/redis does for EV-7).
//
//	go test ./jobs/redis/... -run TestReclaim

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/xaleel/maniflex/jobs"
)

// fakeEntry is one message in the fake's pending list.
type fakeEntry struct {
	id      string
	payload string
	idle    time.Duration // how long it has sat unacked
	acked   bool
	lost    int64 // deliveries beyond the first, as XPENDING counts them
}

// fakeOps models a consumer group's PEL and new-message queue in memory.
type fakeOps struct {
	mu sync.Mutex

	pel    []*fakeEntry // delivered-but-unacked, each with an idle age
	newMsg []*fakeEntry // never-delivered ("`>`") messages

	ensured    bool
	claimCalls int
	readCalls  int
	renewed    map[string]int // id → times its idle was reset via Claim
	dead       []map[string]any
	deadErr    error // when set, AddDead fails with it
	ensureErr  error // when set, the call of that name fails with it
	readErr    error
	claimErr   error
	giveErr    error    // when set, GiveBack fails with it
	given      []string // jobs stored by GiveBack
	countErr   error    // when set, DeliveryCounts fails with it
}

func newFakeOps() *fakeOps { return &fakeOps{renewed: map[string]int{}} }

func (f *fakeOps) EnsureGroup(context.Context, string, string) error {
	if f.ensureErr != nil {
		return f.ensureErr
	}
	f.mu.Lock()
	f.ensured = true
	f.mu.Unlock()
	return nil
}

func (f *fakeOps) ReadGroup(_ context.Context, _, _, _ string, count int64, _ time.Duration) ([]goredis.XStream, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	var msgs []goredis.XMessage
	for len(f.newMsg) > 0 && int64(len(msgs)) < count {
		e := f.newMsg[0]
		f.newMsg = f.newMsg[1:]
		f.pel = append(f.pel, e) // delivery moves it into the PEL, idle 0
		e.idle = 0
		msgs = append(msgs, goredis.XMessage{ID: e.id, Values: map[string]any{"job": e.payload}})
	}
	if len(msgs) == 0 {
		return nil, goredis.Nil
	}
	return []goredis.XStream{{Stream: "s", Messages: msgs}}, nil
}

func (f *fakeOps) AutoClaim(_ context.Context, _, _, _ string, minIdle time.Duration, _ string, count int64) ([]goredis.XMessage, string, error) {
	if f.claimErr != nil {
		return nil, "", f.claimErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimCalls++
	var msgs []goredis.XMessage
	for _, e := range f.pel {
		if int64(len(msgs)) >= count {
			break
		}
		if e.acked || e.idle < minIdle {
			continue
		}
		e.idle = 0 // reclaimed to us: idle resets
		e.lost++
		msgs = append(msgs, goredis.XMessage{ID: e.id, Values: map[string]any{"job": e.payload}})
	}
	return msgs, "0-0", nil
}

func (f *fakeOps) Ack(_ context.Context, _, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.pel {
		if e.id == id {
			e.acked = true
		}
	}
	return nil
}

func (f *fakeOps) GiveBack(_ context.Context, _, _, _, _, id, job string, _ int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.giveErr != nil {
		return false, f.giveErr
	}
	for _, e := range f.pel {
		if e.id == id && !e.acked {
			e.acked = true
			f.given = append(f.given, job)
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeOps) DeliveryCounts(_ context.Context, _, _ string, ids []string) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return nil, f.countErr
	}
	out := map[string]int64{}
	for _, e := range f.pel {
		for _, id := range ids {
			if e.id == id && !e.acked {
				out[id] = 1 + e.lost
			}
		}
	}
	return out, nil
}

func (f *fakeOps) AddDead(_ context.Context, _ string, values map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deadErr != nil {
		return f.deadErr
	}
	f.dead = append(f.dead, values)
	return nil
}

func (f *fakeOps) Claim(_ context.Context, _, _, _ string, ids []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reset []string
	for _, id := range ids {
		for _, e := range f.pel {
			if e.id == id && !e.acked {
				e.idle = 0
				f.renewed[id]++
				reset = append(reset, id)
			}
		}
	}
	return reset, nil
}

func (f *fakeOps) pendingUnacked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.pel {
		if !e.acked {
			n++
		}
	}
	return n
}

// busWith wires a Queue onto a fake, with a short reclaim window so tests can
// express "idle long enough to reclaim" in milliseconds.
func queueWith(ops streamOps, minIdle time.Duration) *Queue {
	return &Queue{
		ops:            ops,
		stream:         "s",
		group:          "g",
		consumerID:     "test-consumer",
		reclaimMinIdle: minIdle,
		pending:        map[string]pendingEntry{},
		promoterStop:   make(chan struct{}),
	}
}

func jobPayload(t *testing.T, id, typ string) string {
	t.Helper()
	b, err := json.Marshal(jobs.Job{ID: id, Type: typ})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The core JB-3 regression: a message abandoned in the PEL (idle past the
// threshold) must be returned by Dequeue even though there is nothing new to
// read. Before the fix, Dequeue read only ">" and never saw it.
func TestReclaim_AbandonedMessageIsRedelivered(t *testing.T) {
	ops := newFakeOps()
	ops.pel = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-a", "email"), idle: time.Minute}}
	q := queueWith(ops, 100*time.Millisecond)

	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 1 || got[0].ID != "job-a" {
		t.Fatalf("reclaim returned %+v, want the abandoned job-a", got)
	}
	// And it is tracked, so the worker's Ack can address it.
	if err := q.Ack(context.Background(), "job-a"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if ops.pendingUnacked() != 0 {
		t.Errorf("job still pending after ack; a crashed worker's job would leak again")
	}
}

// A message that has NOT been idle long enough belongs to a worker that may
// still be alive — reclaiming it would double-run the job.
func TestReclaim_FreshlyDeliveredMessageIsNotReclaimed(t *testing.T) {
	ops := newFakeOps()
	ops.pel = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-a", "email"), idle: 5 * time.Millisecond}}
	q := queueWith(ops, time.Minute)

	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("reclaimed a message idle %v under a %v window — a live worker's job would run twice",
			5*time.Millisecond, time.Minute)
	}
}

// Reclaim takes priority, but when nothing is reclaimable Dequeue must still
// deliver new work.
func TestReclaim_FallsThroughToNewMessages(t *testing.T) {
	ops := newFakeOps()
	ops.newMsg = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-new", "email")}}
	q := queueWith(ops, time.Minute)

	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 1 || got[0].ID != "job-new" {
		t.Fatalf("got %+v, want the new job", got)
	}
	if ops.claimCalls == 0 {
		t.Error("reclaim was never attempted; a crashed worker's backlog would never drain")
	}
	if ops.readCalls == 0 {
		t.Error("new messages were never read")
	}
}

// RenewLease resets the idle clock, so a job a live worker is still running is
// kept out of reclaim range no matter how long it runs.
func TestReclaim_RenewLeaseKeepsALiveJobFromBeingReclaimed(t *testing.T) {
	ops := newFakeOps()
	ops.newMsg = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-long", "email")}}
	q := queueWith(ops, 50*time.Millisecond)
	ctx := context.Background()

	got, err := q.Dequeue(ctx, 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("initial dequeue: got %d err %v", len(got), err)
	}

	// The handler is still running: it ages toward the threshold, but each renew
	// resets it. Simulate several renew cycles with aging in between.
	for range 3 {
		ops.mu.Lock()
		for _, e := range ops.pel {
			e.idle = 40 * time.Millisecond // aged, but still under 50ms
		}
		ops.mu.Unlock()
		if err := q.RenewLease(ctx, "job-long", time.Minute); err != nil {
			t.Fatalf("renew: %v", err)
		}
	}

	if ops.renewed["1-1"] != 3 {
		t.Errorf("idle reset %d times, want 3", ops.renewed["1-1"])
	}

	// Now push it just over the threshold and confirm a second worker's reclaim
	// would only fire once renewal stops.
	ops.mu.Lock()
	for _, e := range ops.pel {
		e.idle = 60 * time.Millisecond
	}
	ops.mu.Unlock()
	reclaimed := q.reclaim(ctx, 10)
	if len(reclaimed) != 1 {
		t.Errorf("after renewal stopped and idle passed the window, reclaim returned %d, want 1", len(reclaimed))
	}
}

// While the dead stream cannot take an undecodable entry, the entry must stay
// pending: acking it then would delete the only copy.
func TestReclaim_MalformedMessageStaysUntilItIsStored(t *testing.T) {
	ops := newFakeOps()
	ops.deadErr = errors.New("redis is full")
	ops.pel = []*fakeEntry{{id: "1-1", payload: "{not json", idle: time.Minute}}
	q := queueWith(ops, time.Millisecond)

	if got, err := q.Dequeue(context.Background(), 10); err != nil || len(got) != 0 {
		t.Fatalf("dequeued %v (err %v), want nothing", got, err)
	}
	if ops.pendingUnacked() != 1 {
		t.Error("the entry was acked although no copy of it was stored")
	}
}

// Jobs queued before Backoff could be read back are already in this form, so
// they must decode; a policy nobody can rebuild costs the schedule, not the job.
func TestDecodeJob_EntriesWrittenByEarlierVersions(t *testing.T) {
	for raw, want := range map[string]jobs.BackoffPolicy{
		`{"ID":"a","Backoff":{"Delay":1000}}`:       jobs.FixedBackoff{Delay: 1000},
		`{"ID":"a","Backoff":{"Base":10,"Max":20}}`: jobs.ExponentialBackoff{Base: 10, Max: 20},
		`{"ID":"a","Backoff":{"Step":5}}`:           nil,
		`{"ID":"a","Backoff":null}`:                 nil,
		`{"ID":"a"}`:                                nil,
	} {
		j, err := decodeJob(raw)
		if err != nil || j.ID != "a" || j.Backoff != want {
			t.Errorf("decodeJob(%s) = %+v, %v; want job a with Backoff %#v", raw, j, err, want)
		}
	}
}

// A reclaimed message that will not decode must be moved aside and acked, not
// retried forever — a retry decodes the same bytes and fails identically.
func TestReclaim_MalformedMessageIsAckedAndSkipped(t *testing.T) {
	ops := newFakeOps()
	ops.pel = []*fakeEntry{
		{id: "1-1", payload: "{not json", idle: time.Minute},
		{id: "1-2", payload: jobPayload(t, "job-ok", "email"), idle: time.Minute},
	}
	q := queueWith(ops, time.Millisecond)

	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 1 || got[0].ID != "job-ok" {
		t.Fatalf("got %+v, want only the decodable job", got)
	}
	// The poison entry must be acked so it stops coming back.
	ops.mu.Lock()
	var poison *fakeEntry
	for _, e := range ops.pel {
		if e.id == "1-1" {
			poison = e
		}
	}
	ops.mu.Unlock()
	if poison == nil || !poison.acked {
		t.Error("undecodable reclaimed message was not acked; it would be reclaimed every sweep forever")
	}
}

// Each delivery counts as an attempt, so a job that is repeatedly reclaimed
// eventually reaches MaxRetry and dies — the reclaim loop cannot run forever on
// a poison-but-decodable job. The one that was lost counts too (audit JOB-3).
func TestReclaim_IncrementsAttemptsSoRetriesAreBounded(t *testing.T) {
	ops := newFakeOps()
	ops.pel = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-a", "email"), idle: time.Minute}}
	q := queueWith(ops, time.Millisecond)

	got := q.reclaim(context.Background(), 10)
	if len(got) != 1 {
		t.Fatalf("reclaim returned %d, want 1", len(got))
	}
	if got[0].Attempts != 2 {
		t.Errorf("Attempts = %d after one reclaim, want 2: the lost delivery and this one", got[0].Attempts)
	}
}

// When the counts cannot be read, the reclaimed job still runs, and the
// delivery that was certainly lost still counts.
func TestReclaim_UnreadableDeliveryCountStillCountsTheLostOne(t *testing.T) {
	ops := newFakeOps()
	ops.countErr = errors.New("NOPERM")
	ops.pel = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-a", "email"), idle: time.Minute}}
	q := queueWith(ops, time.Millisecond)

	got := q.reclaim(context.Background(), 10)
	if len(got) != 1 || got[0].Attempts != 2 {
		t.Errorf("reclaimed %+v, want job-a on attempt 2", got)
	}
}

// The default ConsumerID must be unique per process, not the old fixed
// "worker-0" that made every worker one consumer sharing a single PEL.
func TestReclaim_DefaultConsumerIDIsUnique(t *testing.T) {
	name := defaultConsumerName()
	if name == "" || name == "worker-0" {
		t.Errorf("default consumer ID = %q, want a unique per-process name", name)
	}
	if got := New(nil, Options{}).consumerID; got == "worker-0" {
		t.Errorf("New defaulted ConsumerID to the shared %q", got)
	}
}

// Requeue releases the stream message and stops tracking the job; when that
// fails, the job stays tracked so that the call can be repeated.
func TestReclaim_RequeueUntracksOnlyOnceStored(t *testing.T) {
	ops := newFakeOps()
	ops.pel = []*fakeEntry{{id: "1-1", payload: jobPayload(t, "job-a", "email"), idle: time.Minute}}
	q := queueWith(ops, time.Millisecond)
	ctx := context.Background()
	got, err := q.Dequeue(ctx, 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("dequeue: got %d err %v", len(got), err)
	}

	ops.giveErr = errors.New("connection reset")
	if err := q.Requeue(ctx, got[0], time.Second); err == nil {
		t.Error("Requeue hid the failure")
	}
	if ops.pendingUnacked() != 1 || len(q.pending) != 1 {
		t.Error("a failed Requeue let go of the job")
	}

	ops.giveErr = nil
	if err := q.Requeue(ctx, got[0], time.Second); err != nil {
		t.Fatalf("second Requeue: %v", err)
	}
	if ops.pendingUnacked() != 0 || len(q.pending) != 0 || len(ops.given) != 1 {
		t.Errorf("after Requeue: %d pending, %d tracked, %d stored; want 0, 0, 1",
			ops.pendingUnacked(), len(q.pending), len(ops.given))
	}
}

// Anti-vacuity: with no pending and no new messages, Dequeue returns empty and
// still attempts a reclaim (so recovery is always in the loop) — it must not
// spuriously invent jobs.
func TestReclaim_EmptyQueueReturnsNothing(t *testing.T) {
	ops := newFakeOps()
	q := queueWith(ops, time.Minute)

	got, err := q.Dequeue(context.Background(), 10)
	if err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d jobs from an empty queue, want 0", len(got))
	}
	if ops.claimCalls == 0 {
		t.Error("reclaim was not attempted on an empty queue")
	}
}

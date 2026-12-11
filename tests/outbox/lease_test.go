package outbox_test

// EVT-11 regression tests. One claim leases a whole batch for 30s, but the
// batch is published one row at a time and each Publish may take its own
// timeout, so a slow broker outlasted the lease mid-batch: a second relayer
// then claimed the remaining rows and both published them. The relay now
// renews each row's lease just before publishing it and leaves alone any row
// whose lease has passed to another relayer.
//
// "Time passing" is staged by rewriting lease columns from inside a publish,
// which is exactly what the relay would observe after a long one.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
	"github.com/xaleel/maniflex/events/outbox"
)

// hookPublisher records every published event ID, in order, after running
// hook (if set) for it. The hook runs on the relayer's goroutine mid-batch,
// while the relayer holds no database connection.
type hookPublisher struct {
	mu   sync.Mutex
	ids  []string
	hook func(id string)
}

func (p *hookPublisher) Publish(_ context.Context, e events.Event) error {
	if p.hook != nil {
		p.hook(e.ID)
	}
	p.mu.Lock()
	p.ids = append(p.ids, e.ID)
	p.mu.Unlock()
	return nil
}
func (p *hookPublisher) PublishBatch(ctx context.Context, es []events.Event) error {
	for _, e := range es {
		if err := p.Publish(ctx, e); err != nil {
			return err
		}
	}
	return nil
}
func (p *hookPublisher) Close() error { return nil }

func (p *hookPublisher) published() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.ids...)
}

func (p *hookPublisher) timesPublished(id string) int {
	n := 0
	for _, got := range p.published() {
		if got == id {
			n++
		}
	}
	return n
}

// insertAt writes a valid outbox row with an explicit created_at, so a test
// controls the order the relay must deliver in.
func insertAt(t *testing.T, db *sql.DB, id string, created time.Time) {
	t.Helper()
	payload, err := json.Marshal(makeEvent(id))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO event_outbox (id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		id, "test.created", string(payload), created.UTC()); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

// insertSequence inserts rows whose created_at follow the order given.
func insertSequence(t *testing.T, db *sql.DB, ids ...string) {
	t.Helper()
	t0 := time.Now().Add(-time.Minute)
	for i, id := range ids {
		insertAt(t, db, id, t0.Add(time.Duration(i)*time.Second))
	}
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// TestLease_RenewedBeforeEachPublish: a row whose batch lease has run out
// while earlier rows were published is re-leased before it is published, so
// no other relayer can claim it in the meantime.
func TestLease_RenewedBeforeEachPublish(t *testing.T) {
	db := openTestDB(t)
	insertSequence(t, db, "a", "b")

	var leaseAtPublish, seenAt time.Time
	pub := &hookPublisher{}
	pub.hook = func(id string) {
		switch id {
		case "a": // a long publish: b's share of the batch lease has expired
			mustExec(t, db, `UPDATE event_outbox SET lease_until = ? WHERE id = 'b'`,
				time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
		case "b":
			if err := db.QueryRowContext(context.Background(),
				`SELECT lease_until FROM event_outbox WHERE id = 'b'`).Scan(&leaseAtPublish); err != nil {
				t.Errorf("read b's lease: %v", err)
			}
			seenAt = time.Now()
		}
	}
	bus := outbox.Wrap(pub, db, "sqlite")
	relayUntil(t, bus, outbox.RelayOptions{}, "b shipping", shippedRow(t, db, "b"))

	if !leaseAtPublish.After(seenAt.Add(20 * time.Second)) {
		t.Fatalf("b was published under lease_until %s (at %s); want it renewed ~30s ahead",
			leaseAtPublish, seenAt)
	}
}

// TestLease_RowLeasedToAnotherRelayerIsSkipped: a row another relayer has
// claimed mid-batch is not published by the relayer that lost it.
func TestLease_RowLeasedToAnotherRelayerIsSkipped(t *testing.T) {
	db := openTestDB(t)
	insertSequence(t, db, "a", "b", "c")

	pub := &hookPublisher{}
	pub.hook = func(id string) {
		if id == "a" { // another relayer claimed b after our lease expired
			mustExec(t, db, `UPDATE event_outbox SET lease_id = 'other', lease_until = ? WHERE id = 'b'`,
				time.Now().Add(time.Hour).UTC())
		}
	}
	bus := outbox.Wrap(pub, db, "sqlite")
	// c comes after b in the batch, so once c ships the relayer is past b.
	relayUntil(t, bus, outbox.RelayOptions{}, "c shipping", shippedRow(t, db, "c"))

	if n := pub.timesPublished("b"); n != 0 {
		t.Fatalf("b was published %d time(s) by a relayer that no longer held it", n)
	}
	var leaseID sql.NullString
	if err := db.QueryRowContext(context.Background(),
		`SELECT lease_id FROM event_outbox WHERE id = 'b'`).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if shipped, _, _ := rowState(t, db, "b"); shipped || leaseID.String != "other" {
		t.Fatalf("b: shipped=%v lease_id=%q; want it left unshipped with the other relayer", shipped, leaseID.String)
	}
}

// TestLease_SlowBatchDoesNotRepublishWhatAnotherRelayerShipped: the finding's
// scenario end to end. Relayer A's first publish outlasts the lease on b and
// c; relayer B claims and ships them; A then reaches them and must not ship
// them again. d stays leased to A throughout and proves A finished its batch.
func TestLease_SlowBatchDoesNotRepublishWhatAnotherRelayerShipped(t *testing.T) {
	db := openTestDB(t)
	insertSequence(t, db, "a", "b", "c", "d")

	pub := &hookPublisher{}
	var bus *outbox.Bus
	var once sync.Once
	pub.hook = func(id string) {
		if id != "a" {
			return
		}
		once.Do(func() {
			mustExec(t, db, `UPDATE event_outbox SET lease_until = ? WHERE id IN ('b', 'c')`,
				time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
			ctx, cancel := context.WithTimeout(context.Background(), relayCeiling)
			defer cancel()
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				bus.Relay(outbox.RelayOptions{PollInterval: time.Millisecond}).Start(ctx) //nolint:errcheck
			}()
			waitFor(t, "relayer B shipping b and c", func() bool {
				return shippedRow(t, db, "b")() && shippedRow(t, db, "c")()
			})
			cancel()
			<-stopped
		})
	}
	bus = outbox.Wrap(pub, db, "sqlite")
	relayUntil(t, bus, outbox.RelayOptions{}, "d shipping", shippedRow(t, db, "d"))

	for _, id := range []string{"a", "b", "c", "d"} {
		if n := pub.timesPublished(id); n != 1 {
			t.Errorf("%s published %d times, want 1 (all: %v)", id, n, pub.published())
		}
	}
}

// TestLease_BatchShipsInCreatedOrder: the batch is published oldest first even
// when the table's physical order says otherwise. The claim picks rows by
// created_at, but the SELECT that read them back had no ORDER BY, and on
// Postgres a retried row has already moved in the heap.
func TestLease_BatchShipsInCreatedOrder(t *testing.T) {
	db := openTestDB(t)
	// SQLite would otherwise read the batch through this partial index on
	// created_at and return it in order by accident; without it the read is a
	// table scan in physical order, which is what Postgres does.
	mustExec(t, db, `DROP INDEX event_outbox_unshipped`)
	t0 := time.Now().Add(-time.Minute)
	insertAt(t, db, "second", t0.Add(time.Second)) // physically first
	insertAt(t, db, "first", t0)

	pub := &hookPublisher{}
	bus := outbox.Wrap(pub, db, "sqlite")
	relayUntil(t, bus, outbox.RelayOptions{}, "both shipping",
		func() bool { return shippedRow(t, db, "first")() && shippedRow(t, db, "second")() })

	if got := pub.published(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("published %v, want [first second]", got)
	}
}

// TestLease_BackoffPastAttempt35SchedulesTheFuture: the retry delay used to
// overflow at attempt 35 and land in the past, so the row was retried on
// every poll instead of every 10 minutes.
func TestLease_BackoffPastAttempt35SchedulesTheFuture(t *testing.T) {
	db := openTestDB(t)
	insertSequence(t, db, "late-1")
	mustExec(t, db, `UPDATE event_outbox SET attempts = 34 WHERE id = 'late-1'`)

	bus := outbox.Wrap(&failingPublisher{err: errors.New("broker down")}, db, "sqlite")
	relayUntil(t, bus, outbox.RelayOptions{MaxAttempts: 50}, "the 35th attempt being recorded",
		func() bool { _, n, _ := rowState(t, db, "late-1"); return n >= 35 })

	var next time.Time
	if err := db.QueryRowContext(context.Background(),
		`SELECT next_attempt_at FROM event_outbox WHERE id = 'late-1'`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if want := time.Now().Add(9 * time.Minute); next.Before(want) {
		t.Fatalf("next_attempt_at = %s, want about 10 minutes ahead (after %s)", next, want)
	}
}

// TestLease_UncontendedBatchShipsEveryRowOnce (MUST STILL WORK): with nobody
// else claiming, the renew-and-check step lets every row through exactly once.
func TestLease_UncontendedBatchShipsEveryRowOnce(t *testing.T) {
	db := openTestDB(t)
	ids := []string{"u1", "u2", "u3", "u4", "u5"}
	insertSequence(t, db, ids...)

	pub := &hookPublisher{}
	bus := outbox.Wrap(pub, db, "sqlite")
	relayUntil(t, bus, outbox.RelayOptions{}, "every row shipping", shippedRow(t, db, "u5"))

	got := pub.published()
	if len(got) != len(ids) {
		t.Fatalf("published %v, want each of %v once", got, ids)
	}
	for i, id := range ids {
		if got[i] != id {
			t.Fatalf("published %v, want %v", got, ids)
		}
	}
}

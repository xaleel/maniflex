package sql

// Leases are compared across replicas, so they are measured on the database's
// clock. A replica whose own clock ran ahead reclaimed its peers' running jobs
// that much early (audit JOB-12). The database here is a fake one an hour ahead
// of this process.

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type skewedDB struct {
	ahead    time.Duration
	clockErr error
	execErr  error // what every write fails with

	mu    sync.Mutex
	asked int                            // times the clock was read
	args  map[string][]driver.NamedValue // by leading SQL keyword
}

func (d *skewedDB) Connect(context.Context) (driver.Conn, error) { return skewedConn{d}, nil }
func (d *skewedDB) Driver() driver.Driver                        { return nil }

func (d *skewedDB) record(query string, args []driver.NamedValue) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.args[strings.Fields(query)[0]] = args
}

type skewedConn struct{ db *skewedDB }

func (skewedConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (skewedConn) Close() error                        { return nil }
func (skewedConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }

func (c skewedConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.db.record(query, args)
	if c.db.execErr != nil {
		return nil, c.db.execErr
	}
	return driver.RowsAffected(1), nil
}

func (c skewedConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "clock_timestamp") {
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		c.db.asked++
		if c.db.clockErr != nil {
			return nil, c.db.clockErr
		}
		return &clockRow{at: time.Now().Add(c.db.ahead)}, nil
	}
	c.db.record(query, args)
	return &clockRow{done: true}, nil
}

type clockRow struct {
	at   time.Time
	done bool
}

func (*clockRow) Columns() []string { return []string{"now"} }
func (*clockRow) Close() error      { return nil }
func (r *clockRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done, dest[0] = true, r.at
	return nil
}

// offsets renders each timestamp argument as its distance from now, to the minute.
func (d *skewedDB) offsets(t *testing.T, keyword string) (out []time.Duration) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.args[keyword] {
		if s, ok := a.Value.(string); ok {
			if at := parseTS(s); at != nil {
				out = append(out, time.Until(*at).Round(time.Minute))
			}
		}
	}
	return out
}

func newSkewed(clockErr error) (*skewedDB, *Queue) {
	d := &skewedDB{ahead: time.Hour, clockErr: clockErr, args: map[string][]driver.NamedValue{}}
	return d, New(stdsql.OpenDB(d), WithDriver("postgres"), WithLeaseDuration(10*time.Minute))
}

func sameDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLeaseClock_IsTheDatabases(t *testing.T) {
	d, q := newSkewed(nil)
	ctx := context.Background()
	if _, err := q.Dequeue(ctx, 1); err != nil {
		t.Fatal(err)
	}
	h, m := time.Hour, time.Minute
	// updated_at, then the expiry test.
	if got, want := d.offsets(t, "UPDATE"), []time.Duration{0, h}; !sameDurations(got, want) {
		t.Errorf("sweep compares leases at %v from now, want %v", got, want)
	}
	// not_before is written by the enqueuer's clock and stays on this one; the
	// lease test and the new lease are on the database's.
	if got, want := d.offsets(t, "WITH"), []time.Duration{0, h, 0, h, h + 10*m, 0}; !sameDurations(got, want) {
		t.Errorf("claim timestamps = %v from now, want %v", got, want)
	}
	if err := q.RenewLease(ctx, "j", 5*m); err != nil {
		t.Fatal(err)
	}
	if got, want := d.offsets(t, "UPDATE"), []time.Duration{h + 5*m, h + 5*m, 0}; !sameDurations(got, want) {
		t.Errorf("renewal timestamps = %v from now, want %v", got, want)
	}
	for range 20 {
		if _, err := q.Dequeue(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	if d.asked != 1 {
		t.Errorf("the clock was read %d times, want once: it is not worth a round trip per poll", d.asked)
	}
}

// Without the database's clock the queue still works, on its own.
func TestLeaseClock_FallsBackToThisProcess(t *testing.T) {
	d, q := newSkewed(errors.New("permission denied"))
	if _, err := q.Dequeue(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got, want := d.offsets(t, "UPDATE"), []time.Duration{0, 0}; !sameDurations(got, want) {
		t.Errorf("sweep timestamps = %v from now, want %v", got, want)
	}
}

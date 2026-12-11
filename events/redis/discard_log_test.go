package redis

// EVT-13 regression tests (Redis part). An entry that would not decode, or a
// typed-stream entry of the wrong type, was acknowledged and dropped without a
// word, so a producer that changed the envelope left a consumer that looked
// healthy while discarding everything. Both are still acknowledged, and now
// logged at WARN, at most once per interval.

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

func garbage(id string) goredis.XMessage {
	return goredis.XMessage{ID: id, Values: map[string]any{"payload": "{not json"}}
}

// dispatchAll pushes msgs through dispatch on stream and waits for them.
func dispatchAll(t *testing.T, b *Bus, stream string, d *discards, msgs ...goredis.XMessage) {
	t.Helper()
	sem := make(chan struct{}, 1)
	var wg sync.WaitGroup
	b.dispatch(context.Background(), stream, subWith([]string{"invoice.*"}, noopHandler), msgs, sem, &wg, d)
	wg.Wait()
}

// TestDiscard_UndecodableEntryIsLoggedAndAcked: the first undecodable entry is
// reported with what an operator needs to find it, and still acknowledged.
func TestDiscard_UndecodableEntryIsLoggedAndAcked(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	b := fakeBus(ops)

	dispatchAll(t, b, "test:*", newDiscards(), garbage("1-1"))

	got := logs.find(slog.LevelWarn, "could not be decoded")
	if len(got) != 1 {
		t.Fatalf("got %d WARN lines for an undecodable entry, want 1", len(got))
	}
	for k, want := range map[string]string{"stream": "test:*", "group": "g", "entry_id": "1-1"} {
		if got[0].attrs[k] != want {
			t.Errorf("WARN %s = %v, want %q", k, got[0].attrs[k], want)
		}
	}
	if acked := ops.ackedIDs(); len(acked) != 1 || acked[0] != "1-1" {
		t.Errorf("acked %v, want the undecodable entry acked as before", acked)
	}
}

// TestDiscard_LogIsRateLimited: a burst logs once; the next line after the
// interval says how many were suppressed.
func TestDiscard_LogIsRateLimited(t *testing.T) {
	logs := captureLogs(t)
	b := fakeBus(newStreamFake())
	d := newDiscards()
	d.undecodable.interval = 50 * time.Millisecond

	dispatchAll(t, b, "test:*", d, garbage("1-1"), garbage("1-2"), garbage("1-3"), garbage("1-4"), garbage("1-5"))
	if n := len(logs.find(slog.LevelWarn, "could not be decoded")); n != 1 {
		t.Fatalf("a burst of 5 logged %d lines, want 1", n)
	}

	time.Sleep(60 * time.Millisecond)
	dispatchAll(t, b, "test:*", d, garbage("1-6"))
	got := logs.find(slog.LevelWarn, "could not be decoded")
	if len(got) != 2 {
		t.Fatalf("after the interval got %d lines, want 2", len(got))
	}
	if n, _ := got[1].attrs["suppressed_since_last"].(int64); n != 4 {
		t.Fatalf("suppressed_since_last = %v, want 4", got[1].attrs["suppressed_since_last"])
	}
}

// TestDiscard_ForeignTypeOnTypedStreamIsLogged: a typed stream carries only
// its own type, so anything else on it is worth a line.
func TestDiscard_ForeignTypeOnTypedStreamIsLogged(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	b := fakeBus(ops)

	dispatchAll(t, b, "test:invoice.created", newDiscards(), msg("1-1", "order.created"))

	got := logs.find(slog.LevelWarn, "does not match")
	if len(got) != 1 {
		t.Fatalf("got %d WARN lines for a foreign entry on a typed stream, want 1", len(got))
	}
	if got[0].attrs["type"] != "order.created" {
		t.Errorf("WARN type = %v, want order.created", got[0].attrs["type"])
	}
	if len(ops.ackedIDs()) != 1 {
		t.Errorf("foreign entry not acked")
	}
}

// TestDiscard_NonMatchingHubEntryIsQuiet (MUST STILL WORK): the hub carries
// every event, so skipping the ones a subscription does not want is routine
// and must not log.
func TestDiscard_NonMatchingHubEntryIsQuiet(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	b := fakeBus(ops)

	dispatchAll(t, b, "test:*", newDiscards(), msg("1-1", "order.created"))

	if got := logs.find(slog.LevelWarn, ""); len(got) != 0 {
		t.Fatalf("a routine hub skip logged %q", got[0].msg)
	}
	if len(ops.ackedIDs()) != 1 {
		t.Errorf("non-matching hub entry not acked")
	}
}

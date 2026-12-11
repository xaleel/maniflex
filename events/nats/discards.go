package nats

import (
	"log/slog"
	"sync"
	"time"
)

// discardLogInterval spaces the WARN lines for discarded messages: the first
// is logged at once, then at most one per interval, carrying how many were
// suppressed in between. A subject full of foreign messages would otherwise log
// one line per message.
const discardLogInterval = time.Minute

// discards holds one subscription's rate limits for the messages it
// acknowledges without delivering, one per reason so a count never mixes the
// two.
//
// It duplicates the Redis adapter's on purpose: exporting it from the events
// package, or sharing it through an internal package, would make a logging
// detail a contract between separately versioned modules.
type discards struct {
	undecodable dropReporter
	foreign     dropReporter
}

func newDiscards() *discards {
	return &discards{
		undecodable: dropReporter{interval: discardLogInterval},
		foreign:     dropReporter{interval: discardLogInterval},
	}
}

// dropReporter logs at WARN, at most once per interval.
type dropReporter struct {
	interval time.Duration

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (r *dropReporter) report(msg string, attrs ...any) {
	r.mu.Lock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < r.interval {
		r.suppressed++
		r.mu.Unlock()
		return
	}
	n := r.suppressed
	r.last, r.suppressed = now, 0
	r.mu.Unlock()

	if n > 0 {
		attrs = append(attrs, slog.Int("suppressed_since_last", n))
	}
	slog.Default().Warn(msg, attrs...)
}

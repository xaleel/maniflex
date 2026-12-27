package sql

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// Audit JOB-13: while the sweep fails, the jobs of crashed workers stay stuck on
// running. That must show somewhere, and must not stop new jobs.
func TestSweepFailureIsLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	d, q := newSkewed(nil)
	d.execErr = errors.New("permission denied for UPDATE")
	if _, err := q.Dequeue(context.Background(), 1); err != nil {
		t.Errorf("Dequeue: %v", err)
	}
	if got := log.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "permission denied") {
		t.Errorf("logged %q, want a WARN with the reason", got)
	}
}

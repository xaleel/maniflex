package jobsx_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/db/sqlite"
	"github.com/xaleel/maniflex/jobs"
	"github.com/xaleel/maniflex/scheduled"
	"github.com/xaleel/maniflex/scheduled/jobsx"
)

type jobxArticle struct {
	maniflex.BaseModel
	maniflex.WithDeletedAt
	ExpiresAt *time.Time `json:"expires_at" db:"expires_at" mfx:"scheduled;soft-delete"`
}

func newRunner(t *testing.T) *scheduled.Runner {
	t.Helper()
	server := maniflex.New(maniflex.Config{})
	server.MustRegister(jobxArticle{})

	db, err := sqlite.Open(":memory:", server.Registry())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	server.SetDB(db)
	if err := db.AutoMigrate(context.Background(), server.Registry()); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	past := time.Date(2020, 1, 1, 6, 0, 0, 0, time.UTC)
	meta, _ := server.Registry().Get("jobxArticle")
	if _, err := db.Create(context.Background(), meta, map[string]any{
		"expires_at": past.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	runner, err := scheduled.New(server, scheduled.Config{
		Interval:  time.Hour,
		BatchSize: 500,
		Clock:     func() time.Time { return time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("scheduled.New: %v", err)
	}
	return runner
}

func TestJobHandler_RunsSweep_ReturnsReport(t *testing.T) {
	runner := newRunner(t)
	h := jobsx.JobHandler(runner)

	result, err := h(context.Background(), jobs.Job{Type: jobsx.JobType})
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if result.Output == nil {
		t.Fatal("expected JSON output in Result.Output")
	}

	var out map[string]any
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	deleted, _ := out["deleted"].(float64)
	if deleted != 1 {
		t.Errorf("output.deleted want 1, got %v (full output: %s)", deleted, result.Output)
	}
}

// Sweep reports a failed model or row in Report.Errors and returns nil. Passing
// that on as success recorded a sweep that had done nothing as succeeded, and it
// was never retried (audit JOB-15).
func TestJobHandler_SweepError_ReturnsError(t *testing.T) {
	server := maniflex.New(maniflex.Config{})
	server.MustRegister(jobxArticle{})
	db, err := sqlite.Open(":memory:", server.Registry())
	if err != nil {
		t.Fatal(err)
	}
	server.SetDB(db)
	runner, err := scheduled.New(server, scheduled.Config{Interval: time.Hour, BatchSize: 500})
	if err != nil {
		t.Fatal(err)
	}
	db.Close() // every read fails from here on

	result, err := jobsx.JobHandler(runner)(context.Background(), jobs.Job{})
	if err == nil || !strings.Contains(err.Error(), "jobxArticle") {
		t.Errorf("handler error = %v, want the sweep's, naming the model", err)
	}
	// The report is still there for a caller that wraps the handler.
	if !strings.Contains(string(result.Output), `"errors"`) {
		t.Errorf("output = %s, want the report", result.Output)
	}
}

func TestJobHandler_ReportsSkippedAndTruncated(t *testing.T) {
	result, err := jobsx.JobHandler(newRunner(t))(context.Background(), jobs.Job{})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatal(err)
	}
	if out["skipped"] != 0.0 || out["truncated"] != false {
		t.Errorf("output = %s, want skipped and truncated in it", result.Output)
	}
}

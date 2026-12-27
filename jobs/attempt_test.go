package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// attemptSource records the attempt each call says it is about.
type attemptSource struct {
	mu    sync.Mutex
	ready []Job
	calls []string
}

func (s *attemptSource) note(ctx context.Context, call string) error {
	n, ok := AttemptFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := fmt.Sprintf("%s %d %v", call, n, ok); !slices.Contains(s.calls, c) {
		s.calls = append(s.calls, c)
	}
	return nil
}

func (s *attemptSource) Dequeue(context.Context, int) ([]Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.ready
	s.ready = nil
	return out, nil
}
func (s *attemptSource) Ack(ctx context.Context, id string) error { return s.note(ctx, "ack "+id) }
func (s *attemptSource) Nack(ctx context.Context, id string, _ error, _ time.Duration) error {
	return s.note(ctx, "nack "+id)
}
func (s *attemptSource) Dead(ctx context.Context, id string, _ error) error {
	return s.note(ctx, "dead "+id)
}
func (s *attemptSource) Requeue(ctx context.Context, j Job, _ time.Duration) error {
	return s.note(ctx, "requeue "+j.ID)
}
func (s *attemptSource) RenewLease(ctx context.Context, id string, _ time.Duration) error {
	return s.note(ctx, "renew "+id)
}

// Every call that ends or extends a claim names its attempt. The handler's own
// context does not: calls it makes are about other jobs.
func TestWorker_NamesTheAttemptToItsSource(t *testing.T) {
	src := &attemptSource{ready: []Job{
		{ID: "ok", Type: "ok", Attempts: 2, MaxRetry: 9},
		{ID: "bad", Type: "bad", Attempts: 3, MaxRetry: 9},
		{ID: "last", Type: "bad", Attempts: 9, MaxRetry: 9},
		{ID: "alien", Type: "alien", Attempts: 4, MaxRetry: 9},
		{ID: "cut", Type: "cut", Attempts: 5, MaxRetry: 9},
	}}
	cut := make(chan struct{})
	w, err := NewWorker(WorkerConfig{
		Source: src, Concurrency: 5, LeaseRenew: 5 * time.Millisecond,
		Handlers: map[string]Handler{
			"ok": func(ctx context.Context, _ Job) (Result, error) {
				_ = src.note(ctx, "handler")
				time.Sleep(50 * time.Millisecond) // long enough to be renewed
				return Result{}, nil
			},
			"bad": func(context.Context, Job) (Result, error) { return Result{}, errors.New("x") },
			"cut": func(ctx context.Context, _ Job) (Result, error) {
				close(cut)
				<-ctx.Done()
				return Result{}, ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = w.Run(ctx) }()
	<-cut
	time.Sleep(100 * time.Millisecond)
	cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	if err := w.Shutdown(sctx); err != nil {
		t.Fatal(err)
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	for _, want := range []string{
		"ack ok 2 true", "renew ok 2 true", "nack bad 3 true", "dead last 9 true",
		"requeue alien 4 true", "requeue cut 5 true", "handler 0 false",
	} {
		if !slices.Contains(src.calls, want) {
			t.Errorf("no call %q; got %q", want, src.calls)
		}
	}
}

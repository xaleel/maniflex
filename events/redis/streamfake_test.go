package redis

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// streamFake is a small model of the streams a Bus reads: entries queued per
// stream, consumer groups that exist or not, and a record of what was read,
// created and acked. Unlike fakeOps it delivers through ReadGroup, which is the
// path the sharing, NOGROUP and discard tests exercise.
type streamFake struct {
	mu sync.Mutex

	queues map[string][]goredis.XMessage

	// requireGroups makes ReadGroup answer NOGROUP until EnsureGroup has
	// created the stream's group, the way Redis does.
	requireGroups bool
	groups        map[string]bool
	// ensureErrs are returned by successive EnsureGroup calls, which create
	// nothing while they fail.
	ensureErrs []error

	ensureCalls int
	reads       map[string]int
	acked       []string
}

func newStreamFake() *streamFake {
	return &streamFake{
		queues: map[string][]goredis.XMessage{},
		groups: map[string]bool{},
		reads:  map[string]int{},
	}
}

func (f *streamFake) push(stream string, msgs ...goredis.XMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queues[stream] = append(f.queues[stream], msgs...)
}

func (f *streamFake) dropGroup(stream, group string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.groups, stream+"/"+group)
}

func (f *streamFake) EnsureGroup(_ context.Context, stream, group string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	if len(f.ensureErrs) > 0 {
		err := f.ensureErrs[0]
		f.ensureErrs = f.ensureErrs[1:]
		if err != nil {
			return err
		}
	}
	f.groups[stream+"/"+group] = true
	return nil
}

func (f *streamFake) ReadGroup(ctx context.Context, stream, group, _ string, _ int64, _ time.Duration) ([]goredis.XStream, error) {
	f.mu.Lock()
	f.reads[stream]++
	if f.requireGroups && !f.groups[stream+"/"+group] {
		f.mu.Unlock()
		return nil, errors.New("NOGROUP No such key '" + stream + "' or consumer group '" + group + "' in XREADGROUP with GROUP option")
	}
	if q := f.queues[stream]; len(q) > 0 {
		f.queues[stream] = nil
		f.mu.Unlock()
		return []goredis.XStream{{Stream: stream, Messages: q}}, nil
	}
	f.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Millisecond):
	}
	return nil, goredis.Nil
}

func (f *streamFake) AutoClaim(context.Context, string, string, string, time.Duration, string, int64) ([]goredis.XMessage, string, error) {
	return nil, "0-0", nil
}

func (f *streamFake) Ack(_ context.Context, _, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, id)
	return nil
}

func (f *streamFake) readStreams() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.reads))
	for k, v := range f.reads {
		out[k] = v
	}
	return out
}

func (f *streamFake) ackedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.acked...)
}

func (f *streamFake) ensures() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensureCalls
}

// eventually polls cond for up to 5s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never saw %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type logSink struct {
	mu   sync.Mutex
	recs []logRecord
}

func (s *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.Any()
		return true
	})
	s.mu.Lock()
	s.recs = append(s.recs, rec)
	s.mu.Unlock()
	return nil
}
func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func (s *logSink) find(level slog.Level, substr string) []logRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logRecord
	for _, r := range s.recs {
		if r.level == level && strings.Contains(r.msg, substr) {
			out = append(out, r)
		}
	}
	return out
}

// captureLogs swaps slog.Default for the test. Not parallel-safe.
func captureLogs(t *testing.T) *logSink {
	t.Helper()
	sink := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

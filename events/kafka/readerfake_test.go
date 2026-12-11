package kafka

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"

	"github.com/xaleel/maniflex/events"
)

// fakeReader stands in for a consumer-group reader: FetchMessage hands out
// what the test pushes, or an error it queues, and blocks otherwise until ctx
// ends, as kafka-go's does.
type fakeReader struct {
	cfg     kafkago.ReaderConfig
	msgs    chan kafkago.Message
	errs    chan error
	onClose func()

	mu        sync.Mutex
	committed []int64
	closed    bool
	offset    int64
}

func (r *fakeReader) FetchMessage(ctx context.Context) (kafkago.Message, error) {
	select {
	case m := <-r.msgs:
		return m, nil
	case err := <-r.errs:
		return kafkago.Message{}, err
	case <-ctx.Done():
		return kafkago.Message{}, ctx.Err()
	}
}

func (r *fakeReader) CommitMessages(_ context.Context, msgs ...kafkago.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range msgs {
		r.committed = append(r.committed, m.Offset)
	}
	return nil
}

func (r *fakeReader) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

// push queues value as the next message on partition 0 of the reader's topic
// and returns its offset.
func (r *fakeReader) push(value []byte) int64 {
	r.mu.Lock()
	off := r.offset
	r.offset++
	r.mu.Unlock()
	r.msgs <- kafkago.Message{Topic: r.cfg.Topic, Partition: 0, Offset: off, Value: value}
	return off
}

func (r *fakeReader) pushEvent(t *testing.T, e events.Event) int64 {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return r.push(b)
}

func (r *fakeReader) lastCommitted() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.committed) == 0 {
		return 0, false
	}
	return r.committed[len(r.committed)-1], true
}

func (r *fakeReader) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// readerFactory records every reader a Bus builds.
type readerFactory struct {
	onClose func(kafkago.ReaderConfig)

	mu      sync.Mutex
	readers []*fakeReader
}

func (f *readerFactory) build(cfg kafkago.ReaderConfig) reader {
	r := &fakeReader{cfg: cfg, msgs: make(chan kafkago.Message, 64), errs: make(chan error, 8)}
	if f.onClose != nil {
		r.onClose = func() { f.onClose(cfg) }
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readers = append(f.readers, r)
	return r
}

func (f *readerFactory) all() []*fakeReader {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeReader(nil), f.readers...)
}

// topics lists the topics of the readers built so far, in order.
func (f *readerFactory) topics() []string {
	var out []string
	for _, r := range f.all() {
		out = append(out, r.cfg.Topic)
	}
	return out
}

// reader returns the most recent reader built for topic.
func (f *readerFactory) reader(t *testing.T, topic string) *fakeReader {
	t.Helper()
	for _, r := range slices.Backward(f.all()) {
		if r.cfg.Topic == topic {
			return r
		}
	}
	t.Fatalf("no reader for topic %q; built %v", topic, f.topics())
	return nil
}

func fakeBus(t *testing.T) (*Bus, *readerFactory) {
	t.Helper()
	b := New([]string{"broker:9092"}, "app")
	t.Cleanup(func() { _ = b.Close() })
	f := &readerFactory{}
	b.newReader = f.build
	return b, f
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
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
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, logRecord{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}

func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

// warns returns the WARN records logged so far.
func (s *logSink) warns() []logRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logRecord
	for _, r := range s.recs {
		if r.level == slog.LevelWarn {
			out = append(out, r)
		}
	}
	return out
}

func recordLogs(t *testing.T) *logSink {
	t.Helper()
	s := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(s))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return s
}

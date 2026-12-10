package e2e_test

import (
	"bytes"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/events"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

// Audit EVT-14 (Info): events.Emit discarded json.Marshal's error, so a record
// with no JSON form — a NaN in a computed float, an unmarshalable custom type —
// went out to every subscriber and the outbox as "data":null, with nothing
// logged. It now logs the failure and emits nothing.
//
//	go test ./tests/e2e/... -run TestEmitMarshal

type EvtScore struct {
	maniflex.BaseModel
	Title string  `json:"title" db:"title"`
	Score float64 `json:"score" db:"score"`
}

// lockedBuf is a concurrency-safe log sink: the server logs from its own
// goroutines.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// emitNaNServer emits on create, with a middleware inside Emit that turns the
// record's score into NaN for the moment Emit encodes it, and one outside Emit
// that puts the real value back so the response itself still encodes.
func emitNaNServer(t *testing.T, bus events.Publisher, poison bool) (*testutil.Server, *lockedBuf) {
	t.Helper()
	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var saved any
	srv := testutil.NewServer(t, testutil.Options{
		Models: []any{EvtScore{}},
		Middleware: func(s *maniflex.Server) {
			// Outer: restore after Emit has run.
			s.Pipeline.DB.Register(func(ctx *maniflex.ServerContext, next func() error) error {
				err := next()
				if m, ok := ctx.DBResult.(map[string]any); ok && poison {
					m["score"] = saved
				}
				return err
			}, maniflex.ForOperation(maniflex.OpCreate), maniflex.AtPosition(maniflex.After))
			s.Pipeline.DB.Register(events.Emit(bus),
				maniflex.ForOperation(maniflex.OpCreate), maniflex.AtPosition(maniflex.After))
			// Inner: poison before Emit encodes.
			s.Pipeline.DB.Register(func(ctx *maniflex.ServerContext, next func() error) error {
				err := next()
				if m, ok := ctx.DBResult.(map[string]any); ok && poison {
					saved = m["score"]
					m["score"] = math.NaN()
				}
				return err
			}, maniflex.ForOperation(maniflex.OpCreate), maniflex.AtPosition(maniflex.After))
		},
	})
	return srv, logs
}

func TestEmitMarshal_UnencodableRecordIsNotEmitted(t *testing.T) {
	bus := &collectBus{}
	srv, logs := emitNaNServer(t, bus, true)

	resp := srv.POST("/evt_scores", map[string]any{"title": "a", "score": 1.5})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}

	// Emit publishes in the background; give a would-be publish time to land.
	time.Sleep(200 * time.Millisecond)
	bus.mu.Lock()
	got := append([]events.Event(nil), bus.got...)
	bus.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("emitted %d event(s) with data %q for a record that does not encode",
			len(got), string(got[0].Data))
	}
	if !strings.Contains(logs.String(), "record could not be encoded, event not emitted") {
		t.Errorf("the marshal failure was not logged; logs:\n%s", logs.String())
	}
}

// MUST STILL WORK, and anti-vacuity for the test above: the same server without
// the poison emits the event with its data, so the absence above is the fix and
// not a wiring mistake.
func TestEmitMarshal_EncodableRecordIsEmitted(t *testing.T) {
	bus := &collectBus{}
	srv, _ := emitNaNServer(t, bus, false)

	resp := srv.POST("/evt_scores", map[string]any{"title": "a", "score": 1.5})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}
	payloads := bus.payloads(t, 1)
	if !strings.Contains(payloads[0], `"score":1.5`) {
		t.Errorf("payload %s does not carry the record", payloads[0])
	}
}

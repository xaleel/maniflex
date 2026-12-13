// Package events provides a CloudEvents 1.0-aligned event bus for maniflex.
//
// The core package is stdlib-only. Broker adapters live in sub-packages:
//   - events/inproc  — in-process fan-out (tests, single-binary apps)
//   - events/outbox  — transactional outbox over *sql.DB
//   - events/redis   — Redis Streams (XADD / XREADGROUP)
//   - events/nats    — NATS JetStream
//   - events/kafka   — kafka-go
//   - events/rabbitmq — AMQP 0.9.1 (RabbitMQ)
//   - events/cloudevents — CloudEvents 1.0 binary/structured codec
package events

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/xaleel/maniflex"
)

// Event is a CloudEvents 1.0-aligned event envelope with maniflex extensions.
// CloudEvents 1.0 core attributes are first-class fields; maniflex-specific
// attributes ride as CE extension attributes (lowercase, no underscores per the CE spec).
type Event struct {
	// CloudEvents 1.0 core attributes
	ID       string          `json:"id"`
	Source   string          `json:"source"`
	Type     string          `json:"type"`
	Subject  string          `json:"subject,omitempty"`
	Time     time.Time       `json:"time"`
	DataType string          `json:"datatype,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`

	// maniflex extension attributes
	Model     string             `json:"model,omitempty"`
	Operation maniflex.Operation `json:"operation,omitempty"`
	RecordID  string             `json:"recordid,omitempty"`
	ActorID   string             `json:"actorid,omitempty"`
	TenantID  string             `json:"tenantid,omitempty"`
	TraceID   string             `json:"traceid,omitempty"`
	SchemaVer int                `json:"schemaver,omitempty"`
	Headers   map[string]string  `json:"headers,omitempty"`
}

// Publisher is the producer-only interface. Publish-only backends (SNS,
// transactional outbox) implement this without implementing Subscribe.
type Publisher interface {
	Publish(ctx context.Context, e Event) error
	PublishBatch(ctx context.Context, es []Event) error
	Close() error
}

// Bus extends Publisher with the consumer-side Subscribe method.
// Adapters that support both directions (inproc, Redis, NATS, Kafka) implement Bus.
type Bus interface {
	Publisher
	Subscribe(ctx context.Context, sub Subscription) (Cancel, error)
}

// Cancel stops a subscription. Safe to call multiple times.
type Cancel func()

// AckMode controls how events are acknowledged.
type AckMode int

const (
	// AutoAck acknowledges automatically when the handler returns nil.
	// A non-nil return triggers retry (up to Subscription.MaxRetry times).
	AutoAck AckMode = iota
	// ManualAck is reserved for a future extension.
	ManualAck
)

// Handler processes a single event. Return nil to ack; non-nil to nack and retry.
// Wrap ErrPermanent into the error to skip the remaining retries.
type Handler func(ctx context.Context, e Event) error

// ErrPermanent marks a handler failure that retrying cannot fix: a payload the
// handler rejects, a webhook receiver answering 4xx. When a handler's error
// satisfies errors.Is(err, ErrPermanent), DeliverWithRetry skips the attempts
// it has left and goes straight to Subscription.DLQ — or, with no DLQ, drops
// the event with an ERROR, as it does on exhaustion.
//
// Wrap it rather than returning it bare, so the cause survives:
//
//	return fmt.Errorf("%w: unknown invoice %s", events.ErrPermanent, id)
//	return fmt.Errorf("%w: %w", events.ErrPermanent, err)
var ErrPermanent = errors.New("events: permanent failure")

// Subscription describes which events to consume and how to process them.
type Subscription struct {
	// Group names the consumer group the subscription joins on a broker
	// adapter. Subscriptions with the same Group on the same stream, topic or
	// queue, in this process or another, share its events, each handling a
	// part: what replicas of one service want, and not what two different
	// handlers want, so give each handler its own Group. Default: "default".
	// Ignored by in-process subscriptions, which each receive every event,
	// and by Broadcast ones.
	Group string

	// Broadcast makes the subscription receive every matching event instead
	// of sharing them with its Group, which is then ignored: every broadcast
	// subscription to an event, in this process and in every other, receives
	// it. It is for state each replica keeps for itself, such as the clients
	// connected to that replica's realtime.Hub.
	//
	// Nothing is kept on the broker for a broadcast subscription, so it
	// receives only events published while it runs: none from before
	// Subscribe, and possibly not those published while it reconnects to the
	// broker. A delivery that still fails after MaxRetry is dead-lettered by
	// each subscription it failed in.
	//
	// events/redis, events/nats and events/rabbitmq support it, and
	// in-process subscriptions already receive every event. events/kafka
	// refuses it with an error. A Bus that predates this field ignores it, and
	// the subscription then shares its Group's events.
	Broadcast bool

	// Patterns is a list of glob-style event Type patterns.
	// "invoice.*" matches "invoice.created", "invoice.updated", etc.
	// Translated to broker-native filters where supported. events/kafka
	// accepts exact types only, and refuses a wildcard or an empty list.
	Patterns []string

	// Handler is called for each matching event.
	Handler Handler

	// Concurrency is the number of concurrent handler goroutines. Default: 1.
	Concurrency int

	// AckMode controls acknowledgement. Default: AutoAck.
	AckMode AckMode

	// MaxRetry is the number of retries before sending to the DLQ. Default: 3.
	MaxRetry int

	// Backoff returns the pre-retry delay. Default: linear (attempt × second).
	Backoff func(attempt int) time.Duration

	// DLQ is the event Type published after MaxRetry exhaustion.
	//
	// Empty string disables dead-lettering, and an event whose handler still
	// fails after MaxRetry+1 attempts is then dropped: it is logged at ERROR
	// and acknowledged to the broker, so at-least-once delivery ends there.
	// The alternative would be to leave it unacknowledged, which on a message
	// that fails deterministically means redelivering it for ever. Set this to
	// keep such events instead of losing them.
	DLQ string

	// OnPanic is called when Handler panics, once per panicking attempt, after
	// the panic has been logged and before it is converted into the error that
	// drives retry and dead-lettering. It receives the event being delivered,
	// the recovered value, and the stack captured at the top of the unwind.
	//
	// A panic is contained so one bad event type cannot kill the process, which
	// means it is otherwise visible only as a log line. This is the hook for
	// counting or alerting on it. When nil the panic is only logged.
	//
	// It runs on the delivery goroutine, so it must not block; a panic inside
	// the hook is not recovered again.
	OnPanic func(e Event, recovered any, stack []byte)
}

// TxPublisher is an optional interface implemented by outbox.Bus.
// When the active Publisher implements TxPublisher and a database transaction
// is in flight, Emit calls PublishWithExecer so the outbox INSERT commits
// atomically with the business write.
type TxPublisher interface {
	Publisher
	PublishWithExecer(ctx context.Context, ex SQLExecer, e Event) error
}

// SQLExecer is satisfied by both *sql.DB and *sql.Tx.
// Used by TxPublisher.PublishWithExecer to INSERT outbox rows within an
// existing database transaction without holding a direct *sql.Tx reference.
type SQLExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// DeliverWithRetry calls sub.Handler up to sub.MaxRetry+1 times with
// exponential backoff. If all attempts fail and sub.DLQ is non-empty, the
// event is re-published under the DLQ type via pub so it flows through the
// same broker as the original event.
//
// It reports whether the event was settled — whether this call finished with
// the event disposed of. A broker adapter should acknowledge the message only
// when it was, and otherwise leave it for redelivery (audit C5).
//
// Settled:
//   - the handler succeeded;
//   - retries were exhausted and the event was dead-lettered;
//   - retries were exhausted with no DLQ configured. That is a real loss, and
//     it is logged at ERROR — but withholding the ack would have the broker
//     redeliver a message that fails deterministically, forever, so a bounded
//     drop is the lesser harm. Set Subscription.DLQ to keep these.
//
// A handler error wrapping ErrPermanent ends the attempts early: the event is
// dead-lettered, or dropped, exactly as on exhaustion.
//
// Not settled:
//   - ctx was cancelled between attempts, so delivery was abandoned rather than
//     decided. Acking here loses an event to a shutdown that happened to land
//     between two attempts.
//   - dead-lettering was configured and its publish failed, so the safety net
//     the operator asked for did not catch the event.
//
// Roadmap §11B.11 / checkpoint H11: the retry sleep honours ctx
// cancellation so shutdown doesn't leave handler goroutines blocked on a
// long backoff. The DLQ event gets a fresh ID (downstream dedupers no
// longer see it as a duplicate of the original) and publish errors are
// logged rather than silently swallowed.
func DeliverWithRetry(ctx context.Context, pub Publisher, sub Subscription, e Event) (settled bool) {
	var lastErr error
	attempts := 0
	for attempt := 0; attempt <= sub.MaxRetry; attempt++ {
		attempts++
		err := deliverOnce(ctx, sub, e)
		if err == nil {
			return true
		}
		lastErr = err
		// The handler says no retry can succeed, so spending the remaining
		// attempts only delays the dead-letter (audit EVT-2).
		if errors.Is(err, ErrPermanent) {
			break
		}
		// WARN on each attempt that will be retried; the final failure is
		// reported once by the exhaustion ERROR below. Without this a handler
		// that fails every time would drop events in total silence (NFR-1).
		if attempt < sub.MaxRetry {
			slog.Default().Warn("events: handler failed, retrying",
				slog.String("type", e.Type),
				slog.String("id", e.ID),
				slog.Int("attempt", attempt+1),
				slog.Int("max_attempts", sub.MaxRetry+1),
				slog.String("error", err.Error()))
			if sub.Backoff != nil {
				select {
				case <-ctx.Done():
					// Abandoned, not decided: this event has been neither
					// handled nor dead-lettered nor deliberately dropped. It
					// used to return bare, so the one outcome that loses an
					// event through no fault of the handler was also the only
					// one that left no trace in the log (audit C5).
					slog.Default().Warn("events: delivery abandoned mid-retry, event left unacknowledged",
						slog.String("type", e.Type),
						slog.String("id", e.ID),
						slog.Int("attempt", attempt+1),
						slog.Int("max_attempts", sub.MaxRetry+1),
						slog.String("error", err.Error()),
						slog.String("cause", ctx.Err().Error()))
					return false
				case <-time.After(sub.Backoff(attempt + 1)):
				}
			}
		}
	}
	errStr := ""
	if lastErr != nil {
		errStr = lastErr.Error()
	}
	permanent := errors.Is(lastErr, ErrPermanent)
	if sub.DLQ != "" {
		msg := "events: handler failed after all retries, dead-lettering"
		if permanent {
			msg = "events: handler failed permanently, dead-lettering"
		}
		slog.Default().Error(msg,
			slog.String("type", e.Type),
			slog.String("id", e.ID),
			slog.Int("attempts", attempts),
			slog.String("dlq_type", sub.DLQ),
			slog.String("error", errStr))
		dlq := e
		dlq.ID = newID() // fresh ID so downstream dedupers see this as a new event
		dlq.Type = sub.DLQ
		newHeaders := make(map[string]string, len(e.Headers)+1)
		for k, v := range e.Headers {
			newHeaders[k] = v
		}
		newHeaders["original_type"] = e.Type
		newHeaders["original_id"] = e.ID
		dlq.Headers = newHeaders
		if err := pub.Publish(ctx, dlq); err != nil {
			slog.Default().Error("events: DLQ publish failed",
				slog.String("dlq_type", sub.DLQ),
				slog.String("original_id", e.ID),
				slog.String("error", err.Error()))
			// The safety net did not catch it, so do not let the adapter ack as
			// though it had. Left unacknowledged, the broker brings the event
			// back and the dead-letter publish is retried with it.
			return false
		}
	} else {
		msg := "events: handler failed after all retries, event dropped (no DLQ configured)"
		if permanent {
			msg = "events: handler failed permanently, event dropped (no DLQ configured)"
		}
		slog.Default().Error(msg,
			slog.String("type", e.Type),
			slog.String("id", e.ID),
			slog.Int("attempts", attempts),
			slog.String("error", errStr))
	}
	// Dead-lettered, or deliberately dropped. Either way the event has been
	// disposed of and the adapter should acknowledge it.
	return true
}

// deliverOnce calls sub.Handler for one attempt, converting a panic into an
// error so a bug in application code fails that attempt rather than killing the
// process.
//
// The handler used to be called bare, and every broker dispatches it on a
// goroutine of its own with no recover of its own, so a panic unwound into the
// Go runtime and took the binary down — one bad event type ending every other
// subscription and the HTTP server with it. Jobs already held this line;
// jobs.Worker.runHandler recovers and nacks (audit H2).
//
// A panic is a failed delivery, so the error it becomes flows into exactly the
// retry and dead-lettering path a returned error takes: a handler that panics
// once and then succeeds has delivered its event, and one that panics every
// time exhausts its attempts and dead-letters.
//
// It is reported at ERROR with its stack on every panicking attempt, whether or
// not a later retry succeeds. A returned error says a delivery failed; a panic
// says the handler is broken, and the stack is the only record of where.
func deliverOnce(ctx context.Context, sub Subscription, e Event) (err error) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		// Captured at the top of the unwind — the goroutine stack shrinks as it
		// unwinds any further.
		stack := debug.Stack()
		slog.Default().Error("events: handler panicked",
			slog.String("type", e.Type),
			slog.String("id", e.ID),
			slog.String("panic", fmt.Sprintf("%+v", rec)),
			slog.String("stack", string(stack)))
		if sub.OnPanic != nil {
			sub.OnPanic(e, rec, stack)
		}
		err = fmt.Errorf("events: handler panicked: %+v", rec)
	}()
	return sub.Handler(ctx, e)
}

// NewID returns a fresh event identifier in the format Publish assigns. Exported
// for subpackages that mint events of their own — the outbox relayer needs one
// when it dead-letters, so that the dead-letter is a new event downstream rather
// than a duplicate of the one that failed.
func NewID() string { return newID() }

// newID returns a ULID-format identifier: 48-bit millisecond timestamp followed
// by 80 random bits, encoded as 26 Crockford base32 characters.
// Pure stdlib, no third-party dependencies.
func newID() string {
	ms := time.Now().UnixMilli()
	var b [16]byte
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := io.ReadFull(rand.Reader, b[6:]); err != nil {
		panic("events: entropy read: " + err.Error())
	}
	return crockfordEncode(b)
}

const crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// crockfordEncode encodes 16 bytes (128 bits) as 26 Crockford base32 characters.
// The final group covers 3 bits from byte 15 (128 bits used, 130 encoded, 2 zero-padded).
func crockfordEncode(b [16]byte) string {
	dst := make([]byte, 26)
	for i := 0; i < 26; i++ {
		bit := i * 5
		byteIdx := bit / 8
		bitOff := uint(bit % 8)
		var v byte
		if bitOff <= 3 {
			v = (b[byteIdx] >> (3 - bitOff)) & 0x1f
		} else {
			hi := b[byteIdx] << (bitOff - 3)
			var lo byte
			if byteIdx+1 < 16 {
				lo = b[byteIdx+1] >> (11 - bitOff)
			}
			v = (hi | lo) & 0x1f
		}
		dst[i] = crockfordAlphabet[v]
	}
	return string(dst)
}

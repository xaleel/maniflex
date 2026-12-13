package nats

// These run against a real JetStream server, because what they pin down is the
// server's and nats.go's behaviour, which no seam can show: who owns a durable
// consumer, when a message is acknowledged, and what a drain completes. They
// skip unless MANIFLEX_TEST_NATS_URL names a server started with JetStream:
//
//	nats-server -js -a 127.0.0.1 -p 4222 &
//	MANIFLEX_TEST_NATS_URL=nats://127.0.0.1:4222 go test ./events/nats/ -run TestServer
//
// Each test makes its own stream and subject namespace and deletes the stream
// afterwards, so they can share a server with anything else.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsclient "github.com/nats-io/nats.go"

	"github.com/xaleel/maniflex/events"
)

type jsEnv struct {
	url    string
	js     natsclient.JetStreamContext
	stream string
	prefix string
}

func jetStream(t *testing.T) *jsEnv {
	t.Helper()
	url := os.Getenv("MANIFLEX_TEST_NATS_URL")
	if url == "" {
		t.Skip("set MANIFLEX_TEST_NATS_URL to a JetStream server (nats-server -js) to run")
	}
	nc := connectNATS(t, url)
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	var id [4]byte
	_, _ = rand.Read(id[:])
	env := &jsEnv{url: url, js: js, stream: "MFX_" + hex.EncodeToString(id[:]), prefix: "mfx" + hex.EncodeToString(id[:])}
	if _, err := js.AddStream(&natsclient.StreamConfig{Name: env.stream, Subjects: []string{env.prefix + ".>"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = js.DeleteStream(env.stream) })
	return env
}

func connectNATS(t *testing.T, url string) *natsclient.Conn {
	t.Helper()
	nc, err := natsclient.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// bus returns a Bus on its own connection, as a separate replica would have.
func (e *jsEnv) bus(t *testing.T) *Bus {
	t.Helper()
	b, err := New(connectNATS(t, e.url), e.stream)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (e *jsEnv) typ(s string) string { return e.prefix + "." + s }

func (e *jsEnv) durable(group, pattern string) string {
	return durableName(group, patternToSubject(pattern))
}

func (e *jsEnv) consumer(t *testing.T, group, pattern string) (*natsclient.ConsumerInfo, error) {
	t.Helper()
	return e.js.ConsumerInfo(e.stream, e.durable(group, pattern))
}

// precreate makes the durable for (group, pattern) the way nats.go makes one,
// with the given AckWait, as an operator or an earlier version would have.
func (e *jsEnv) precreate(t *testing.T, group, pattern string, ackWait time.Duration) {
	t.Helper()
	if _, err := e.js.AddConsumer(e.stream, &natsclient.ConsumerConfig{
		Durable:        e.durable(group, pattern),
		DeliverSubject: natsclient.NewInbox(),
		DeliverGroup:   sanitise(group),
		FilterSubject:  patternToSubject(pattern),
		AckPolicy:      natsclient.AckExplicitPolicy,
		AckWait:        ackWait,
	}); err != nil {
		t.Fatal(err)
	}
}

func (e *jsEnv) publish(t *testing.T, b *Bus, typ, id string) {
	t.Helper()
	if err := b.Publish(context.Background(), events.Event{ID: id, Type: typ}); err != nil {
		t.Fatal(err)
	}
}

func subscribeNATS(t *testing.T, b *Bus, group string, h events.Handler, patterns ...string) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{Group: group, Patterns: patterns, Handler: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return cancel
}

func collect(got chan<- string) events.Handler {
	return func(_ context.Context, e events.Event) error {
		got <- e.ID
		return nil
	}
}

func expectIDs(t *testing.T, got <-chan string, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case id := <-got:
			if id != w {
				t.Fatalf("got event %q, want %q", id, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for event %q", w)
		}
	}
}

func expectNothing(t *testing.T, got <-chan string, within time.Duration) {
	t.Helper()
	select {
	case id := <-got:
		t.Fatalf("got event %q, want none", id)
	case <-time.After(within):
	}
}

func waitConsumer(t *testing.T, what string, e *jsEnv, group, pattern string, cond func(*natsclient.ConsumerInfo) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := e.consumer(t, group, pattern)
		if err == nil && cond(info) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (last info %+v, err %v)", what, info, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Audit EVT-9: nats.go deletes a consumer it created itself on Unsubscribe or
// Drain, so Cancel removed the durable and its acknowledgement position.
func TestServer_CancelKeepsTheDurable(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	cancel := subscribeNATS(t, b, "g", func(context.Context, events.Event) error { return nil }, env.typ("invoice.created"))
	cancel()
	if _, err := env.consumer(t, "g", env.typ("invoice.created")); err != nil {
		t.Fatalf("the durable is gone after Cancel: %v", err)
	}
}

func TestServer_CloseKeepsTheDurable(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	subscribeNATS(t, b, "g", func(context.Context, events.Event) error { return nil }, env.typ("invoice.created"))
	_ = b.Close()
	if _, err := env.consumer(t, "g", env.typ("invoice.created")); err != nil {
		t.Fatalf("the durable is gone after Close: %v", err)
	}
}

// What losing the durable meant: the next start created a fresh one at
// DeliverAll and replayed every retained event, handled or not.
func TestServer_ResubscribeResumesAfterTheLastAck(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	typ := env.typ("invoice.created")
	got := make(chan string, 16)

	cancel := subscribeNATS(t, b, "g", collect(got), typ)
	env.publish(t, b, typ, "e1")
	expectIDs(t, got, "e1")
	waitConsumer(t, "e1 to be acknowledged", env, "g", typ, func(i *natsclient.ConsumerInfo) bool {
		return i.AckFloor.Consumer >= 1
	})
	cancel()

	env.publish(t, b, typ, "e2")
	subscribeNATS(t, b, "g", collect(got), typ)
	expectIDs(t, got, "e2")
	expectNothing(t, got, 300*time.Millisecond)
}

// The replica that created the durable took it with it when it stopped, and
// the replicas bound to it went quiet without an error.
func TestServer_ReplicaCancelLeavesTheOthersConsuming(t *testing.T) {
	env := jetStream(t)
	typ := env.typ("invoice.created")
	first, second := env.bus(t), env.bus(t)

	cancelFirst := subscribeNATS(t, first, "g", func(context.Context, events.Event) error { return nil }, typ)
	got := make(chan string, 16)
	subscribeNATS(t, second, "g", collect(got), typ)
	cancelFirst()

	for _, id := range []string{"a", "b", "c"} {
		env.publish(t, second, typ, id)
	}
	expectIDs(t, got, "a", "b", "c")
}

// The adapter acknowledges what was settled, after the handler. nats.go acks
// on its own when the callback returns unless told not to, and the callback
// returns as soon as the handler goroutine is started.
func TestServer_AckWaitsForTheHandler(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	typ := env.typ("invoice.created")
	started, release := make(chan struct{}), make(chan struct{})
	subscribeNATS(t, b, "g", func(context.Context, events.Event) error {
		close(started)
		<-release
		return nil
	}, typ)

	env.publish(t, b, typ, "e1")
	<-started
	time.Sleep(100 * time.Millisecond) // room for an early ack to land
	info, err := env.consumer(t, "g", typ)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumAckPending != 1 {
		t.Errorf("NumAckPending = %d while the handler runs, want 1: the message was acknowledged before it was handled",
			info.NumAckPending)
	}
	close(release)
	waitConsumer(t, "the settled message to be acknowledged", env, "g", typ, func(i *natsclient.ConsumerInfo) bool {
		return i.NumAckPending == 0 && i.AckFloor.Consumer >= 1
	})
}

// A delivery whose dead-lettering failed is left unacknowledged and comes back
// on AckWait, as the delivery matrix promises. The durable is created first
// with a short AckWait, in the shape nats.go gives one, which also shows a
// durable made by an earlier version is bound rather than replaced.
func TestServer_UnsettledDeliveryIsRedelivered(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	typ := env.typ("invoice.created")
	env.precreate(t, "g", typ, time.Second)

	var calls atomic.Int32
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Group: "g", Patterns: []string{typ}, MaxRetry: 1,
		Backoff: func(int) time.Duration { return 0 },
		DLQ:     "mfxnostream.dlq", // no stream captures it, so the publish fails
		Handler: func(context.Context, events.Event) error {
			calls.Add(1)
			// Permanent: one call per delivery, so a second call is a redelivery.
			return fmt.Errorf("handler failed: %w", events.ErrPermanent)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	env.publish(t, b, typ, "e1")
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("handler ran %d time(s); the unsettled message was not redelivered", calls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Close let the drain run to completion rather than closing the connection
// underneath it, so messages the client had already buffered are handled and
// their acknowledgements reach the server.
func TestServer_CloseLetsTheDrainFinish(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	typ := env.typ("invoice.created")
	var started atomic.Int32
	first := make(chan struct{})
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Group: "g", Patterns: []string{typ}, Concurrency: 1,
		Handler: func(context.Context, events.Event) error {
			if started.Add(1) == 1 {
				close(first)
			}
			time.Sleep(100 * time.Millisecond)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	for _, id := range []string{"a", "b", "c"} {
		env.publish(t, b, typ, id)
	}
	<-first
	time.Sleep(20 * time.Millisecond) // let the client buffer the other two
	_ = b.Close()

	if n := started.Load(); n != 3 {
		t.Errorf("%d of 3 buffered messages were handled by the time Close returned", n)
	}
	waitConsumer(t, "the handled messages to be acknowledged", env, "g", typ, func(i *natsclient.ConsumerInfo) bool {
		return i.AckFloor.Consumer >= 2
	})
}

// A handler that runs past AckWait is reported in progress, so the server does
// not redeliver its message to another member while it is still running.
func TestServer_SlowHandlerIsNotRedeliveredMidRun(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	typ := env.typ("invoice.created")
	env.precreate(t, "g", typ, time.Second)

	var calls atomic.Int32
	done := make(chan struct{})
	subscribeNATS(t, b, "g", func(context.Context, events.Event) error {
		if calls.Add(1) == 1 {
			defer close(done)
		}
		time.Sleep(2500 * time.Millisecond)
		return nil
	}, typ)

	env.publish(t, b, typ, "e1")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never finished")
	}
	waitConsumer(t, "the message to be acknowledged", env, "g", typ, func(i *natsclient.ConsumerInfo) bool {
		return i.AckFloor.Consumer >= 1
	})
	if n := calls.Load(); n != 1 {
		t.Errorf("handler ran %d times for one message: it was redelivered while still running", n)
	}
}

func broadcastNATS(t *testing.T, b *Bus, h events.Handler, patterns ...string) events.Cancel {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{Broadcast: true, Patterns: patterns, Handler: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return cancel
}

func (e *jsEnv) consumerCount(t *testing.T) int {
	t.Helper()
	info, err := e.js.StreamInfo(e.stream)
	if err != nil {
		t.Fatal(err)
	}
	return info.State.Consumers
}

// The realtime hub's case: each replica's Broadcast subscription receives
// every event, beside the app's own subscription in the default group. Group
// subscriptions would have split the events between the replicas, and the
// app's would have been refused.
func TestServer_BroadcastReachesEveryReplica(t *testing.T) {
	env := jetStream(t)
	a, b := env.bus(t), env.bus(t)
	all := env.typ("*")
	gotA, gotB, app := make(chan string, 16), make(chan string, 16), make(chan string, 16)
	broadcastNATS(t, a, collect(gotA), all)
	broadcastNATS(t, b, collect(gotB), all)
	subscribeNATS(t, a, "", collect(app), all)

	ids := []string{"e0", "e1", "e2", "e3", "e4", "e5"}
	for _, id := range ids {
		env.publish(t, a, env.typ("widget.made"), id)
	}
	expectIDs(t, gotA, ids...)
	expectIDs(t, gotB, ids...)
	expectIDs(t, app, ids...)
}

// It starts at the events published after Subscribe: an ephemeral consumer
// with the stream's default policy would deliver everything the stream holds.
func TestServer_BroadcastStartsAtSubscribe(t *testing.T) {
	env := jetStream(t)
	b := env.bus(t)
	env.publish(t, b, env.typ("widget.made"), "old")
	got := make(chan string, 16)
	broadcastNATS(t, b, collect(got), env.typ("*"))
	env.publish(t, b, env.typ("widget.made"), "new")
	expectIDs(t, got, "new")
	expectNothing(t, got, 100*time.Millisecond)
}

// No consumer outlives a Broadcast subscription: Cancel deletes its own, and
// the server deletes the one of a replica that went away without cancelling.
func TestServer_BroadcastLeavesNoConsumer(t *testing.T) {
	env := jetStream(t)
	cancel := broadcastNATS(t, env.bus(t), func(context.Context, events.Event) error { return nil }, env.typ("*"))
	var infos []*natsclient.ConsumerInfo
	for info := range env.js.Consumers(env.stream) {
		infos = append(infos, info)
	}
	if len(infos) != 1 {
		t.Fatalf("%d consumers while subscribed, want 1", len(infos))
	}
	// An ordered consumer: nothing to acknowledge, so nothing is redelivered
	// to it, and it starts at the next message.
	if cfg := infos[0].Config; cfg.Durable != "" || cfg.AckPolicy != natsclient.AckNonePolicy ||
		cfg.DeliverPolicy != natsclient.DeliverNewPolicy {
		t.Errorf("consumer config durable=%q ack=%v deliver=%v, want an unnamed, unacknowledged one from new messages",
			cfg.Durable, cfg.AckPolicy, cfg.DeliverPolicy)
	}
	cancel()
	if n := env.consumerCount(t); n != 0 {
		t.Errorf("%d consumers after Cancel, want 0", n)
	}

	nc := connectNATS(t, env.url)
	b, err := New(nc, env.stream)
	if err != nil {
		t.Fatal(err)
	}
	broadcastNATS(t, b, func(context.Context, events.Event) error { return nil }, env.typ("*"))
	nc.Close()
	deadline := time.Now().Add(15 * time.Second)
	for env.consumerCount(t) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the consumer of a closed connection is still on the server")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// addStream makes a stream holding subjects, deleted after the test, and
// returns its name.
func (e *jsEnv) addStream(t *testing.T, subjects ...string) string {
	t.Helper()
	var id [4]byte
	_, _ = rand.Read(id[:])
	name := "MFX_" + hex.EncodeToString(id[:])
	if _, err := e.js.AddStream(&natsclient.StreamConfig{Name: name, Subjects: subjects}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.js.DeleteStream(name) })
	return name
}

// Every stream on the server holds ">", the subject of the pattern "*", so
// any second stream, here another application's, made the lookup by subject
// refuse a "*" subscription, which realtime.Hub always makes. The Bus's own
// stream is consumed then.
func TestServer_EverySubjectOnAServerWithOtherStreams(t *testing.T) {
	env := jetStream(t)
	env.addStream(t, "other"+env.prefix+".>")
	b := env.bus(t)
	got, gotB := make(chan string, 16), make(chan string, 16)
	subscribeNATS(t, b, "", collect(got), "*")
	broadcastNATS(t, b, collect(gotB), "*")
	env.publish(t, b, env.typ("widget.made"), "e1")
	expectIDs(t, got, "e1")
	expectIDs(t, gotB, "e1")
	if _, err := env.consumer(t, "default", "*"); err != nil {
		t.Errorf("the durable is not on the Bus's stream: %v", err)
	}
}

// When several streams hold a subject, the Bus's own stream is the one
// consumed, and nothing from the others reaches the subscription.
func TestServer_SubjectHeldBySeveralStreamsUsesTheBusStream(t *testing.T) {
	env := jetStream(t)
	base := env.prefix + "x"
	env.addStream(t, base+".a.>")
	mine := env.addStream(t, base+".b.>")
	b, err := New(connectNATS(t, env.url), mine)
	if err != nil {
		t.Fatal(err)
	}
	got, gotB := make(chan string, 16), make(chan string, 16)
	subscribeNATS(t, b, "", collect(got), base+".*")
	broadcastNATS(t, b, collect(gotB), base+".*")
	env.publish(t, b, base+".a.made", "theirs")
	env.publish(t, b, base+".b.made", "mine")
	expectIDs(t, got, "mine")
	expectIDs(t, gotB, "mine")
	expectNothing(t, got, 100*time.Millisecond)
	expectNothing(t, gotB, 100*time.Millisecond)
}

// When several streams hold a subject and the Bus's stream is not one of
// them, there is no stream to choose, and the error names those that hold it.
// Only they count: listing every stream on the server would find the Bus's
// own, and bind a consumer there that receives nothing.
func TestServer_SubjectHeldBySeveralOtherStreamsIsRefused(t *testing.T) {
	env := jetStream(t)
	base := env.prefix + "x"
	holding := []string{env.addStream(t, base+".a.>"), env.addStream(t, base+".b.>")}
	slices.Sort(holding)
	b := env.bus(t)
	for _, broadcast := range []bool{false, true} {
		cancel, err := b.Subscribe(context.Background(), events.Subscription{
			Patterns: []string{base + ".*"}, Broadcast: broadcast, Handler: noopHandler,
		})
		if err == nil {
			cancel()
			t.Fatalf("broadcast=%v: Subscribe succeeded on the Bus's stream, which does not hold the subject", broadcast)
		}
		want := "streams " + strings.Join(holding, ", ") + " all hold"
		if !errors.Is(err, natsclient.ErrNoMatchingStream) || !strings.Contains(err.Error(), want) {
			t.Errorf("broadcast=%v: error %q, want ErrNoMatchingStream naming %v", broadcast, err, holding)
		}
	}
}

// A subject that one stream holds is consumed from it whatever stream the Bus
// was created for, as before: New's argument went unused until several
// streams could hold a subject, so a wrong name in it must keep working.
func TestServer_SubjectHeldByOneStreamIgnoresTheBusStream(t *testing.T) {
	env := jetStream(t)
	b, err := New(connectNATS(t, env.url), "MFX_NO_SUCH_STREAM")
	if err != nil {
		t.Fatal(err)
	}
	got, gotB := make(chan string, 16), make(chan string, 16)
	subscribeNATS(t, b, "", collect(got), env.typ("*"))
	broadcastNATS(t, b, collect(gotB), env.typ("*"))
	env.publish(t, b, env.typ("widget.made"), "e1")
	expectIDs(t, got, "e1")
	expectIDs(t, gotB, "e1")
}

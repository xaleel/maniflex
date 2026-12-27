package rabbitmq

// Against a real broker: what the fakes model, checked against amqp091-go and
// RabbitMQ. Skipped unless MANIFLEX_TEST_RABBITMQ_URL names one:
//
//	podman run -d --rm --name mfx-rabbit -p 127.0.0.1:5672:5672 \
//	  -e RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS="-setcookie mfx" rabbitmq:4-alpine
//	MANIFLEX_TEST_RABBITMQ_URL=amqp://guest:guest@127.0.0.1:5672/ \
//	  go test ./events/rabbitmq/ -run TestServer
//
// Each test uses its own Prefix, so its exchange and queues are its own.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/xaleel/maniflex/events"
)

func rabbitURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("MANIFLEX_TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("MANIFLEX_TEST_RABBITMQ_URL not set")
	}
	return url
}

func testPrefix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "mfx" + hex.EncodeToString(b)
}

// countingDialer dials url and remembers each connection, so a test can drop
// the latest and count the redials.
type countingDialer struct {
	url   string
	mu    sync.Mutex
	conns []*amqp.Connection
}

func (d *countingDialer) dial() (*amqp.Connection, error) {
	c, err := amqp.Dial(d.url)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	return c, nil
}

func (d *countingDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.conns)
}

// drop closes the connection the bus holds, as a broker restart would.
func (d *countingDialer) drop(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	c := d.conns[len(d.conns)-1]
	d.mu.Unlock()
	if err := c.Close(); err != nil {
		t.Fatalf("drop: %v", err)
	}
}

func (d *countingDialer) cleanup(t *testing.T) {
	t.Cleanup(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, c := range d.conns {
			_ = c.Close()
		}
	})
}

// removeNames deletes what a test declared under prefix once it is done, so
// a shared broker does not collect them. Registered before the bus, so it runs
// after the bus's own cleanup: deleting a queue under a live consumer would
// read as a drop.
func removeNames(t *testing.T, url, prefix string) {
	t.Cleanup(func() {
		conn, err := amqp.Dial(url)
		if err != nil {
			return
		}
		defer conn.Close()
		ch, err := conn.Channel()
		if err != nil {
			return
		}
		for _, g := range []string{"a", "b", "default"} {
			_, _ = ch.QueueDelete(prefix+"."+g, false, false, false)
		}
		_ = ch.ExchangeDelete(prefix+".events", false, false)
	})
}

func dialerBus(t *testing.T, opts Options) (*Bus, *countingDialer) {
	t.Helper()
	d := &countingDialer{url: rabbitURL(t)}
	d.cleanup(t)
	if opts.Prefix == "" {
		opts.Prefix = testPrefix(t)
		removeNames(t, d.url, opts.Prefix)
	}
	if opts.ReconnectBackoff == (events.ReadBackoff{}) {
		opts.ReconnectBackoff = events.ReadBackoff{Min: 20 * time.Millisecond, Max: 40 * time.Millisecond}
	}
	b, err := NewWithDialer(d.dial, opts)
	if err != nil {
		t.Fatalf("NewWithDialer: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, d
}

// collector subscribes group on b and returns the IDs it handles.
func collector(t *testing.T, b *Bus, group string) <-chan string {
	t.Helper()
	got := make(chan string, 64)
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Group:    group,
		Patterns: []string{"widget.*"},
		Handler: func(_ context.Context, e events.Event) error {
			got <- e.ID
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Subscribe %s: %v", group, err)
	}
	t.Cleanup(cancel)
	return got
}

// publishSoon publishes e, retrying while the bus is still reconnecting.
func publishSoon(t *testing.T, b *Bus, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := b.Publish(context.Background(), events.Event{ID: id, Type: "widget.created", Time: time.Now()})
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Publish %s: %v", id, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func expectID(t *testing.T, got <-chan string, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case id := <-got:
			if id == want {
				return
			}
		case <-timeout:
			t.Fatalf("event %s was not delivered", want)
		}
	}
}

// EVT-8 on a broker: a drop under three subscriptions is redialed once, and
// all of them resume. With the default backoff the old code redialed about
// twenty times a second, for as long as it ran.
func TestServer_SubscriptionsResumeAfterOneRedial(t *testing.T) {
	b, d := dialerBus(t, Options{ReconnectBackoff: events.ReadBackoff{
		Min: events.DefaultReadBackoffMin, Max: events.DefaultReadBackoffMax,
	}})
	subs := []<-chan string{collector(t, b, "a"), collector(t, b, "b"), collector(t, b, "default")}
	publishSoon(t, b, "before")
	for _, got := range subs {
		expectID(t, got, "before")
	}

	d.drop(t)
	publishSoon(t, b, "after")
	for _, got := range subs {
		expectID(t, got, "after")
	}
	time.Sleep(time.Second)

	if n := d.count(); n != 2 {
		t.Errorf("%d connections dialed, want 2: the first and one redial", n)
	}
}

// A bus that only publishes redials too.
func TestServer_PublishOnlyBusRecovers(t *testing.T) {
	b, d := dialerBus(t, Options{})
	listener, _ := dialerBus(t, Options{Prefix: b.opts.Prefix})
	got := collector(t, listener, "a")

	d.drop(t)
	if err := b.Publish(context.Background(), events.Event{ID: "lost", Type: "widget.created"}); err == nil {
		t.Fatal("Publish on the dropped connection succeeded")
	}
	publishSoon(t, b, "recovered")
	expectID(t, got, "recovered")
	if n := d.count(); n != 2 {
		t.Errorf("%d connections dialed, want 2", n)
	}
}

// EVT-10 on a broker: Close is not a drop.
func TestServer_CloseIsQuiet(t *testing.T) {
	logs := recordLogs(t)
	var reported atomic.Int32
	prefix := testPrefix(t)
	removeNames(t, rabbitURL(t), prefix)
	conn, err := amqp.Dial(rabbitURL(t))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	b, err := New(conn, Options{
		Prefix:               prefix,
		OnSubscriptionClosed: func(string, error) { reported.Add(1) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	collector(t, b, "a")

	dialed, dd := dialerBus(t, Options{})
	collector(t, dialed, "a")

	for _, bus := range []*Bus{b, dialed} {
		if err := bus.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	time.Sleep(200 * time.Millisecond)

	if n := reported.Load(); n != 0 {
		t.Errorf("Close was reported to OnSubscriptionClosed %d times", n)
	}
	if e := logs.errors(); len(e) != 0 {
		t.Errorf("Close logged at ERROR: %+v", e)
	}
	if n := dd.count(); n != 1 {
		t.Errorf("the dialer bus dialed %d connections, want only the first", n)
	}
	if err := b.Publish(context.Background(), events.Event{ID: "x", Type: "widget.created"}); !errors.Is(err, ErrBusClosed) {
		t.Errorf("Publish after Close = %v, want ErrBusClosed", err)
	}
	if err := b.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

// EVT-12 on a broker: the default prefix keeps the names, a Prefix separates
// two buses on one vhost.
func TestServer_PrefixSeparatesBuses(t *testing.T) {
	shop, _ := dialerBus(t, Options{})
	audit, _ := dialerBus(t, Options{})
	fromShop, fromAudit := collector(t, shop, "default"), collector(t, audit, "default")

	publishSoon(t, shop, "s1")
	publishSoon(t, audit, "a1")
	expectID(t, fromShop, "s1")
	expectID(t, fromAudit, "a1")
	select {
	case id := <-fromShop:
		t.Errorf("the shop bus received %s from the audit bus", id)
	case id := <-fromAudit:
		t.Errorf("the audit bus received %s from the shop bus", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestServer_DefaultPrefixKeepsTheNames(t *testing.T) {
	group := testPrefix(t) // a group of its own on the shared default names
	t.Cleanup(func() {
		conn, err := amqp.Dial(rabbitURL(t))
		if err != nil {
			return
		}
		defer conn.Close()
		if c, err := conn.Channel(); err == nil {
			_, _ = c.QueueDelete("maniflex."+group, false, false, false)
		}
	})
	conn, err := amqp.Dial(rabbitURL(t))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	b, err := New(conn)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	collector(t, b, group)

	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err := ch.ExchangeDeclarePassive("maniflex.events", "topic", true, false, false, false, nil); err != nil {
		t.Errorf("exchange maniflex.events: %v", err)
	}
	ch2, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch2.Close()
	if _, err := ch2.QueueDeclarePassive("maniflex."+group, true, false, false, false, nil); err != nil {
		t.Errorf("queue maniflex.%s: %v", group, err)
	}
}

// EVT-13 on a broker: a body that will not decode is logged and rejected.
func TestServer_UndecodableMessageIsLogged(t *testing.T) {
	logs := recordLogs(t)
	b, _ := dialerBus(t, Options{})
	got := collector(t, b, "a")

	conn, err := amqp.Dial(rabbitURL(t))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.PublishWithContext(context.Background(), b.exchange(), "widget.created", false, false,
		amqp.Publishing{MessageId: "raw-1", Body: []byte("{not json")}); err != nil {
		t.Fatalf("raw publish: %v", err)
	}
	// MUST STILL WORK: the subscription carries on past it. The two publishes
	// travel on different connections, so either may arrive first.
	publishSoon(t, b, "after")
	expectID(t, got, "after")

	waitFor(t, "the undecodable message to be logged", func() bool { return len(logs.warns()) > 0 })
	if w := logs.warns(); len(w) != 1 || w[0].attrs["message_id"] != "raw-1" {
		t.Errorf("WARNs %+v, want one naming message raw-1", w)
	}
}

// broadcaster starts a Broadcast subscription on b and returns the IDs it
// handles, and the names of the queues it declares, one per session.
func broadcaster(t *testing.T, b *Bus) (got <-chan string, queues <-chan string, cancel events.Cancel) {
	t.Helper()
	names := make(chan string, 8)
	b.newConsumer = func(conn connection) (consumerChannel, error) {
		ch, err := channelOn(conn)
		if err != nil {
			return nil, err
		}
		return namingChannel{amqpConsumerChannel{ch: ch}, names}, nil
	}
	ids := make(chan string, 64)
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns:  []string{"widget.*"},
		Broadcast: true,
		Handler: func(_ context.Context, e events.Event) error {
			select {
			case ids <- e.ID:
			default: // a test that stopped reading must not wedge Cancel
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	return ids, names, cancel
}

// namingChannel reports the name of each temporary queue once it is bound. An
// event published any earlier, when the queue is only declared or consumed, has
// no route to it and is dropped.
type namingChannel struct {
	amqpConsumerChannel
	names chan<- string
}

func (n namingChannel) QueueBind(queue, bindingKey, exchange string) error {
	err := n.amqpConsumerChannel.QueueBind(queue, bindingKey, exchange)
	if err == nil {
		select {
		case n.names <- queue:
		default: // a test that stopped reading must not wedge the subscription
		}
	}
	return err
}

func nextQueue(t *testing.T, queues <-chan string) string {
	t.Helper()
	select {
	case q := <-queues:
		return q
	case <-time.After(5 * time.Second):
		t.Fatal("no queue was declared")
		return ""
	}
}

// queueGone reports whether the broker has deleted queue. Another
// connection's exclusive queue answers a passive declare with 405, so only a
// 404 means it is gone.
func queueGone(t *testing.T, url, queue string) bool {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ch.QueueDeclarePassive(queue, false, true, true, false, nil)
	var amqpErr *amqp.Error
	return errors.As(err, &amqpErr) && amqpErr.Code == amqp.NotFound
}

// The realtime hub's case: each replica's Broadcast subscription receives
// every event, beside the app's own subscription in the default group. Group
// subscriptions would have split the events between the replicas, and the
// app's would have been refused.
func TestServer_BroadcastReachesEveryReplica(t *testing.T) {
	a, _ := dialerBus(t, Options{})
	b, _ := dialerBus(t, Options{Prefix: a.opts.Prefix})
	gotA, _, _ := broadcaster(t, a)
	gotB, _, _ := broadcaster(t, b)
	app := collector(t, a, "default")

	ids := []string{"e0", "e1", "e2", "e3", "e4", "e5"}
	for _, id := range ids {
		publishSoon(t, a, id)
	}
	for name, got := range map[string]<-chan string{"replica a": gotA, "replica b": gotB, "the app": app} {
		for _, id := range ids {
			select {
			case g := <-got:
				if g != id {
					t.Fatalf("%s received %s, want %s", name, g, id)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not receive %s", name, id)
			}
		}
	}
}

// A Broadcast subscription's queue goes with it: a drop deletes it, after which
// the subscription declares a new one and resumes, and Cancel deletes that.
func TestServer_BroadcastLeavesNoQueue(t *testing.T) {
	url := rabbitURL(t)
	b, d := dialerBus(t, Options{})
	got, queues, cancel := broadcaster(t, b)
	first := nextQueue(t, queues)
	publishSoon(t, b, "before")
	expectID(t, got, "before")

	d.drop(t)
	second := nextQueue(t, queues)
	if second == first {
		t.Fatalf("the rebuilt subscription reused queue %s", first)
	}
	if !queueGone(t, url, first) {
		t.Errorf("queue %s outlived the connection that declared it", first)
	}
	publishSoon(t, b, "after")
	expectID(t, got, "after")

	cancel()
	waitFor(t, "Cancel to delete the queue", func() bool { return queueGone(t, url, second) })
}

// failingBindChannel binds one key to an exchange that does not exist, which
// the broker answers by closing the channel, as it does any failed bind.
type failingBindChannel struct {
	namingChannel
	key string
}

func (f failingBindChannel) QueueBind(queue, bindingKey, exchange string) error {
	if bindingKey == f.key {
		exchange = "maniflex.no-such-exchange"
	}
	return f.namingChannel.QueueBind(queue, bindingKey, exchange)
}

// A Broadcast subscription whose bind fails leaves no queue on the broker.
// RabbitMQ deletes the queue only once it has had a consumer, so bound before
// Consume it stayed, bound to the patterns bound so far and collecting their
// events, until the connection closed.
func TestServer_BroadcastWhoseBindFailsLeavesNoQueue(t *testing.T) {
	url := rabbitURL(t)
	b, _ := dialerBus(t, Options{})
	names := make(chan string, 8)
	b.newConsumer = func(conn connection) (consumerChannel, error) {
		ch, err := channelOn(conn)
		if err != nil {
			return nil, err
		}
		return failingBindChannel{namingChannel{amqpConsumerChannel{ch: ch}, names}, "order.placed"}, nil
	}
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns: []string{"widget.*", "order.placed"}, Broadcast: true, Handler: noop,
	})
	if err == nil {
		cancel()
		t.Fatal("Subscribe succeeded although a bind failed")
	}
	queue := nextQueue(t, names)
	waitFor(t, "the failed subscription's queue to be deleted", func() bool { return queueGone(t, url, queue) })
}

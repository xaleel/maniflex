package redis

// Against a real Redis: what the broadcast fake models, checked against
// go-redis and the server. Skipped unless MANIFLEX_TEST_REDIS_ADDR names one:
//
//	podman run -d --rm --name mfx-redis -p 127.0.0.1:6379:6379 redis:7-alpine
//	MANIFLEX_TEST_REDIS_ADDR=127.0.0.1:6379 go test ./events/redis/ -run TestServer
//
// Each test uses its own prefix and deletes its streams afterwards.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/xaleel/maniflex/events"
)

type redisEnv struct {
	addr   string
	admin  *goredis.Client
	prefix string
}

func redisServer(t *testing.T) *redisEnv {
	t.Helper()
	addr := os.Getenv("MANIFLEX_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set MANIFLEX_TEST_REDIS_ADDR to a Redis server to run")
	}
	var id [4]byte
	_, _ = rand.Read(id[:])
	env := &redisEnv{addr: addr, prefix: "mfx" + hex.EncodeToString(id[:])}
	env.admin = env.client(t)
	t.Cleanup(func() {
		keys, _ := env.admin.Keys(context.Background(), env.prefix+":*").Result()
		if len(keys) > 0 {
			_ = env.admin.Del(context.Background(), keys...).Err()
		}
	})
	return env
}

func (e *redisEnv) client(t *testing.T) *goredis.Client {
	t.Helper()
	c := goredis.NewClient(&goredis.Options{Addr: e.addr})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// bus returns a Bus on its own client, as a separate replica would have.
func (e *redisEnv) bus(t *testing.T) *Bus {
	t.Helper()
	return New(e.client(t), e.prefix)
}

func (e *redisEnv) publish(t *testing.T, b *Bus, id string) {
	t.Helper()
	if err := b.Publish(context.Background(), events.Event{ID: id, Type: "widget.made", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func receiveAll(t *testing.T, got <-chan string, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case id := <-got:
			if id != w {
				t.Fatalf("received %q, want %q", id, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("did not receive %q", w)
		}
	}
}

func receiveNothing(t *testing.T, got <-chan string, within time.Duration) {
	t.Helper()
	select {
	case id := <-got:
		t.Fatalf("received %q, want nothing", id)
	case <-time.After(within):
	}
}

func subscribeTo(t *testing.T, b *Bus, broadcast bool, got chan<- string) {
	t.Helper()
	cancel, err := b.Subscribe(context.Background(), events.Subscription{
		Patterns:  []string{"widget.*"},
		Broadcast: broadcast,
		Handler: func(_ context.Context, e events.Event) error {
			select {
			case got <- e.ID:
			default: // a test that stopped reading must not wedge Cancel
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Subscribe(broadcast=%v): %v", broadcast, err)
	}
	t.Cleanup(cancel)
}

// The realtime hub's case: each replica's Broadcast subscription receives
// every event, beside the app's own subscription in the default group, and the
// only consumer group on the stream is the app's. Group subscriptions would
// have split the events between the replicas, and the app's would have been
// refused.
func TestServer_BroadcastReachesEveryReplica(t *testing.T) {
	env := redisServer(t)
	a, b := env.bus(t), env.bus(t)
	gotA, gotB, app := make(chan string, 16), make(chan string, 16), make(chan string, 16)
	subscribeTo(t, a, true, gotA)
	subscribeTo(t, b, true, gotB)
	subscribeTo(t, a, false, app)

	ids := []string{"e0", "e1", "e2", "e3", "e4", "e5"}
	for _, id := range ids {
		env.publish(t, a, id)
	}
	receiveAll(t, gotA, ids...)
	receiveAll(t, gotB, ids...)
	receiveAll(t, app, ids...)

	groups, err := env.admin.XInfoGroups(context.Background(), a.hubKey()).Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Name != "default" {
		t.Errorf("consumer groups on the hub: %+v, want only the app's", groups)
	}
}

// It starts at the events published after Subscribe, though the stream keeps
// the earlier ones.
func TestServer_BroadcastStartsAtSubscribe(t *testing.T) {
	env := redisServer(t)
	b := env.bus(t)
	env.publish(t, b, "old")
	got := make(chan string, 16)
	subscribeTo(t, b, true, got)
	env.publish(t, b, "new")
	receiveAll(t, got, "new")
	receiveNothing(t, got, 100*time.Millisecond)
}

// A read the server cut off resumes after the last entry received, so what was
// published meanwhile arrives once.
func TestServer_BroadcastResumesAfterADroppedConnection(t *testing.T) {
	env := redisServer(t)
	b := env.bus(t)
	b.opts.ClaimInterval = time.Hour
	got := make(chan string, 16)
	subscribeTo(t, b, true, got)
	publisher := New(env.admin, env.prefix)
	env.publish(t, publisher, "before")
	receiveAll(t, got, "before")

	// Every connection but the admin's, which publishes.
	killed, err := env.admin.ClientKillByFilter(context.Background(), "TYPE", "normal", "SKIPME", "yes").Result()
	if err != nil {
		t.Fatal(err)
	}
	if killed == 0 {
		t.Fatal("no connection was dropped")
	}
	env.publish(t, publisher, "during")
	env.publish(t, publisher, "after")
	receiveAll(t, got, "during", "after")
	receiveNothing(t, got, 100*time.Millisecond)
}

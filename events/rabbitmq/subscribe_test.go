package rabbitmq

// EVT-12: subscriptions in one Group share the queue "<Prefix>.<Group>", and
// RabbitMQ hands its messages to their consumers in turn, so two subscriptions
// in the same Group on one Bus each received part of the events and acked the
// rest away as not their own. Subscribe now refuses the second. The bus also
// takes a Prefix, so services on one vhost need not share the exchange and the
// queues.
//
//	go test ./events/rabbitmq/ -run 'TestSubscribe_|TestPrefix'

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/xaleel/maniflex/events"
)

func subscribeOn(b *Bus, ctx context.Context, group string, patterns ...string) (events.Cancel, error) {
	return b.Subscribe(ctx, events.Subscription{
		Group:    group,
		Patterns: patterns,
		Handler:  func(context.Context, events.Event) error { return nil },
	})
}

func TestSubscribe_RefusesASecondSubscriptionInTheSameGroup(t *testing.T) {
	br := &fakeBroker{}
	b := busOnBroker(br, true)
	cancel, err := subscribeOn(b, context.Background(), "billing", "invoice.*")
	if err != nil {
		t.Fatalf("first Subscribe: %v", err)
	}
	defer cancel()

	// Different patterns do not help: the group is one queue.
	_, err = subscribeOn(b, context.Background(), "billing", "receipt.*")
	if err == nil {
		t.Fatal("a second subscription in the same group was accepted")
	}
	for _, want := range []string{`"maniflex.billing"`, `"billing"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if n := br.count(); n != 1 {
		t.Errorf("the refused Subscribe opened a channel (%d in all)", n)
	}
}

// MUST STILL WORK: different groups are different queues.
func TestSubscribe_DifferentGroupsRunSideBySide(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	for _, g := range []string{"billing", "audit"} {
		cancel, err := subscribeOn(b, context.Background(), g, "invoice.*")
		if err != nil {
			t.Fatalf("Subscribe %s: %v", g, err)
		}
		defer cancel()
	}
}

func TestSubscribe_FailedOpenHoldsNothing(t *testing.T) {
	br := &fakeBroker{openErrs: []error{errBrokerDown}}
	b := busOnBroker(br, true)
	if _, err := subscribeOn(b, context.Background(), "billing"); !errors.Is(err, errBrokerDown) {
		t.Fatalf("Subscribe = %v, want the open error", err)
	}
	cancel, err := subscribeOn(b, context.Background(), "billing")
	if err != nil {
		t.Fatalf("Subscribe after a failed one: %v", err)
	}
	cancel()
}

func TestSubscribe_CancelReleasesTheQueue(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	for i := range 50 {
		cancel, err := subscribeOn(b, context.Background(), "billing")
		if err != nil {
			t.Fatalf("Subscribe #%d after Cancel: %v", i, err)
		}
		cancel()
	}
}

func TestSubscribe_EndedContextReleasesTheQueue(t *testing.T) {
	b := busOnBroker(&fakeBroker{}, true)
	ctx, end := context.WithCancel(context.Background())
	if _, err := subscribeOn(b, ctx, "billing"); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	end()
	waitFor(t, "the queue to be released", func() bool {
		cancel, err := subscribeOn(b, context.Background(), "billing")
		if err != nil {
			return false
		}
		cancel()
		return true
	})
}

// A New bus cannot rebuild a dropped subscription. Once it has reported the
// death, the queue is free for the caller to subscribe again.
func TestSubscribe_ReportedDeathReleasesTheQueue(t *testing.T) {
	br := &fakeBroker{}
	reported := make(chan struct{})
	b := busOnBroker(br, false, Options{
		OnSubscriptionClosed: func(string, error) { close(reported) },
	})
	recordLogs(t)
	if _, err := subscribeOn(b, context.Background(), "billing"); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	br.at(0).drop()
	<-reported
	waitFor(t, "the queue to be released", func() bool {
		cancel, err := subscribeOn(b, context.Background(), "billing")
		if err != nil {
			return false
		}
		cancel()
		return true
	})
}

// ── Prefix ──────────────────────────────────────────────────────────────────

// prefixed subscribes group "billing" on a bus with Prefix "shop".
func prefixed(t *testing.T) *fakeChannel {
	t.Helper()
	ch := newFakeChannel()
	cancel, err := subscribeOn(busOn(ch, Options{Prefix: "shop"}), context.Background(), "billing", "invoice.*")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(cancel)
	return ch
}

func TestPrefix_NamesTheExchange(t *testing.T) {
	ch := prefixed(t)
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.exchanges) != 1 || ch.exchanges[0] != "shop.events" {
		t.Errorf("declared exchanges %v, want [shop.events]", ch.exchanges)
	}
	if len(ch.bindsOn) != 1 || ch.bindsOn[0] != "shop.events" {
		t.Errorf("bound on %v, want [shop.events]", ch.bindsOn)
	}
}

func TestPrefix_NamesTheQueue(t *testing.T) {
	ch := prefixed(t)
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.queues) != 1 || ch.queues[0] != "shop.billing" {
		t.Errorf("declared queues %v, want [shop.billing]", ch.queues)
	}
}

// MUST STILL WORK: without a Prefix the names are the ones the bus has always
// used, so an upgrade keeps its queues and their messages.
func TestPrefix_DefaultKeepsTheNames(t *testing.T) {
	ch := newFakeChannel()
	cancel, err := subscribeOn(busOn(ch), context.Background(), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.exchanges) != 1 || ch.exchanges[0] != "maniflex.events" {
		t.Errorf("declared exchanges %v, want [maniflex.events]", ch.exchanges)
	}
	if len(ch.queues) != 1 || ch.queues[0] != "maniflex.default" {
		t.Errorf("declared queues %v, want [maniflex.default]", ch.queues)
	}
	if len(ch.bindsOn) != 1 || ch.bindsOn[0] != "maniflex.events" {
		t.Errorf("bound on %v, want [maniflex.events]", ch.bindsOn)
	}
}

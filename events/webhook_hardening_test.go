package events_test

// Audit EVT-2 (High) and EVT-3 (Medium), both in events.Webhook.
//
// EVT-2: every 4xx returned nil — "success or permanent client error" — so a
// 429 or 408, both transient, was acknowledged as delivered after one try, and
// a rotated secret (401) or moved endpoint (404) silently discarded every later
// event. Retries and the DLQ never engaged, and nothing was logged.
//
// EVT-3: the default client followed redirects to any origin, re-sending the
// signed body and every cfg.Headers entry (API keys) to wherever the receiver
// pointed; retries on a network error ran back to back; there was no way to
// inject a client; and the signature carried no timestamp, so a receiver could
// not refuse a replay.
//
//	go test ./events/ -run TestWebhookHardening

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xaleel/maniflex/events"
	"github.com/xaleel/maniflex/pkg/integration"
)

// dlqPub records what DeliverWithRetry dead-letters.
type dlqPub struct {
	mu  sync.Mutex
	got []events.Event
}

func (p *dlqPub) Publish(_ context.Context, e events.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, e)
	return nil
}
func (p *dlqPub) PublishBatch(context.Context, []events.Event) error { return nil }
func (p *dlqPub) Close() error                                       { return nil }
func (p *dlqPub) published() []events.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]events.Event(nil), p.got...)
}

// statusSequence answers with codes[i] on the i-th request, repeating the last.
func statusSequence(t *testing.T, codes ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(n.Add(1)) - 1
		w.WriteHeader(codes[min(i, len(codes)-1)])
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestWebhookHardening_TransientStatusesAreRetried(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout} {
		srv, n := statusSequence(t, code, http.StatusOK)
		h := events.Webhook(events.WebhookConfig{URL: srv.URL, MaxRetries: 2, Timeout: time.Second})
		if err := h(context.Background(), webhookEvent()); err != nil {
			t.Errorf("%d then 200: got %v, want delivered", code, err)
		}
		if got := n.Load(); got != 2 {
			t.Errorf("%d: %d request(s), want 2 — a transient status must be retried", code, got)
		}
	}
}

// Out of in-handler retries, a transient status is an ordinary error, so the
// subscription's own retries still apply — it must not be marked permanent.
func TestWebhookHardening_ExhaustedTransientIsNotPermanent(t *testing.T) {
	srv, _ := statusSequence(t, http.StatusTooManyRequests)
	h := events.Webhook(events.WebhookConfig{URL: srv.URL, Timeout: time.Second})
	err := h(context.Background(), webhookEvent())
	if err == nil {
		t.Fatal("429 returned nil: the event is acked as delivered")
	}
	if errors.Is(err, events.ErrPermanent) {
		t.Errorf("429 marked permanent (%v): the subscription would skip its retries", err)
	}
}

func TestWebhookHardening_ClientErrorsArePermanent(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 410, 422} {
		srv, n := statusSequence(t, code)
		h := events.Webhook(events.WebhookConfig{URL: srv.URL, MaxRetries: 3, Timeout: time.Second})
		err := h(context.Background(), webhookEvent())
		if !errors.Is(err, events.ErrPermanent) {
			t.Errorf("%d: got %v, want an error wrapping ErrPermanent", code, err)
		}
		if got := n.Load(); got != 1 {
			t.Errorf("%d: %d request(s), want 1", code, got)
		}
	}
}

// End to end through DeliverWithRetry: a 404 reaches the DLQ after one request,
// not after MaxRetry+1 of them, and not never.
func TestWebhookHardening_PermanentFailureIsDeadLettered(t *testing.T) {
	srv, n := statusSequence(t, http.StatusNotFound)
	pub := &dlqPub{}
	sub := events.Subscription{
		Handler:  events.Webhook(events.WebhookConfig{URL: srv.URL, Timeout: time.Second}),
		MaxRetry: 3,
		Backoff:  func(int) time.Duration { return 0 },
		DLQ:      "webhook.failed",
	}

	if !events.DeliverWithRetry(context.Background(), pub, sub, webhookEvent()) {
		t.Error("dead-lettered delivery reported unsettled")
	}
	if got := n.Load(); got != 1 {
		t.Errorf("receiver hit %d time(s), want 1", got)
	}
	if got := pub.published(); len(got) != 1 || got[0].Type != "webhook.failed" {
		t.Fatalf("published %v, want one webhook.failed dead-letter", got)
	}
}

func TestWebhookHardening_RetryAfterIsHonoured(t *testing.T) {
	var (
		mu    sync.Mutex
		times []time.Time
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		first := len(times) == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := events.Webhook(events.WebhookConfig{URL: srv.URL, MaxRetries: 1, Timeout: time.Second})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := times[1].Sub(times[0]); gap < 900*time.Millisecond {
		t.Errorf("retried %v after a Retry-After: 1, want about a second", gap)
	}
}

// A network error is retried after a pause, not within the same millisecond.
func TestWebhookHardening_NetworkRetriesAreSpaced(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var (
		mu    sync.Mutex
		times []time.Time
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			times = append(times, time.Now())
			mu.Unlock()
			c.Close() // drop the connection: a network error for the client
		}
	}()

	h := events.Webhook(events.WebhookConfig{URL: "http://" + ln.Addr().String(), MaxRetries: 2, Timeout: time.Second})
	if err := h(context.Background(), webhookEvent()); err == nil || errors.Is(err, events.ErrPermanent) {
		t.Fatalf("got %v, want a retryable error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(times) < 3 {
		t.Fatalf("%d connection(s), want 3", len(times))
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < 40*time.Millisecond {
			t.Errorf("attempt %d followed %d after %v: retries run back to back", i+1, i, gap)
		}
	}
}

// The redirect target must not receive the body or the API-key header.
func TestWebhookHardening_CrossOriginRedirectIsRefused(t *testing.T) {
	var leaked atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer recv.Close()

	h := events.Webhook(events.WebhookConfig{
		URL:        recv.URL,
		Secret:     "s",
		Headers:    map[string]string{"X-Api-Key": "secret-key"},
		MaxRetries: 2,
		Timeout:    time.Second,
	})
	err := h(context.Background(), webhookEvent())
	if got := leaked.Load(); got != 0 {
		t.Fatalf("redirect target received %d request(s) carrying the signed body and API key", got)
	}
	if !errors.Is(err, events.ErrPermanent) {
		t.Errorf("got %v, want a permanent failure — retrying cannot change the redirect", err)
	}
}

// MUST STILL WORK: a redirect within the receiver's own origin is followed.
func TestWebhookHardening_SameOriginRedirectIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusPermanentRedirect)
	})
	var got atomic.Int32
	mux.HandleFunc("/new", func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := events.Webhook(events.WebhookConfig{URL: srv.URL + "/old", Timeout: time.Second})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	if got.Load() != 1 {
		t.Error("same-origin redirect was not followed")
	}
}

type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestWebhookHardening_HTTPClientIsUsed(t *testing.T) {
	srv, _ := statusSequence(t, http.StatusOK)
	tr := &countingTransport{}
	h := events.Webhook(events.WebhookConfig{URL: srv.URL, HTTPClient: &http.Client{Transport: tr}})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatal(err)
	}
	if tr.n.Load() != 1 {
		t.Error("the injected client's transport was not used")
	}
}

// An explicit CheckRedirect on the injected client is the documented override.
func TestWebhookHardening_ExplicitCheckRedirectOverrides(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer recv.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	h := events.Webhook(events.WebhookConfig{URL: recv.URL, HTTPClient: client, Timeout: time.Second})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatal(err)
	}
	if reached.Load() != 1 {
		t.Error("an explicit CheckRedirect did not override the default policy")
	}
	if client.Timeout != 0 {
		t.Error("the caller's client was mutated; it must be copied")
	}
}

// The opt-in timestamp signs "<ts>.<body>" — the scheme
// integration.WebhookReceiver verifies — so the two halves of this repo
// interoperate.
func TestWebhookHardening_TimestampVerifiesAtWebhookReceiver(t *testing.T) {
	var handled atomic.Int32
	recv := &integration.WebhookReceiver{
		Secret:             "whsec",
		HeaderKey:          "X-Webhook-Signature",
		EventHeaderKey:     "X-Event",
		TimestampHeaderKey: "X-Webhook-Timestamp",
	}
	srv := httptest.NewServer(recv.Handler(map[string]integration.WebhookHandler{
		"invoice.created": func(http.ResponseWriter, *http.Request, []byte) error {
			handled.Add(1)
			return nil
		},
	}))
	defer srv.Close()

	h := events.Webhook(events.WebhookConfig{
		URL:             srv.URL,
		Secret:          "whsec",
		TimestampHeader: "X-Webhook-Timestamp",
		Headers:         map[string]string{"X-Event": "invoice.created"},
		Timeout:         time.Second,
	})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatalf("WebhookReceiver refused the timestamped signature: %v", err)
	}
	if handled.Load() != 1 {
		t.Error("receiver handler did not run")
	}
}

// MUST STILL WORK: without TimestampHeader the signature is over the body
// alone, exactly as receivers built before the field expect.
func TestWebhookHardening_DefaultSignatureIsBodyOnly(t *testing.T) {
	var sig, ts string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sig = r.Header.Get("X-Webhook-Signature")
		ts = r.Header.Get("X-Webhook-Timestamp")
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := events.Webhook(events.WebhookConfig{URL: srv.URL, Secret: "k", Timeout: time.Second})
	if err := h(context.Background(), webhookEvent()); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte("k"))
	mac.Write(body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); sig != want {
		t.Errorf("signature %q, want body-only %q", sig, want)
	}
	if ts != "" {
		t.Errorf("timestamp header %q sent without TimestampHeader", ts)
	}
}

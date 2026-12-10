package events

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// WebhookConfig controls HTTP event delivery.
type WebhookConfig struct {
	// URL to POST each event to.
	URL string
	// Secret signs the JSON body with HMAC-SHA256.
	// The signature is sent in X-Webhook-Signature: sha256=<hex>.
	// Leave empty to disable signing.
	Secret string
	// Timeout for each HTTP POST. Default: 5s, or HTTPClient's own Timeout when
	// that is set. A negative value disables the timeout.
	Timeout time.Duration
	// MaxRetries is the number of retry attempts on a network error, a 5xx, a
	// 408 or a 429. Default: 0. Attempts are spaced by a short jittered backoff,
	// or by the receiver's Retry-After (capped at 30s) when it sends one.
	//
	// Any other non-2xx answer is final: the handler returns an error wrapping
	// ErrPermanent, so the subscription dead-letters the event without spending
	// its own retries on it.
	MaxRetries int
	// Headers are added to every webhook request.
	Headers map[string]string

	// HTTPClient sends the requests, for a custom Transport — a proxy, or a
	// dialer that refuses private addresses when URLs come from tenants. It is
	// copied before use. A nil CheckRedirect gets the default same-origin
	// policy; set one explicitly to override it. Default: a plain client.
	//
	// Redirects to another scheme, host or port are refused by default and the
	// delivery fails permanently: following one would re-send the signed body
	// and every entry in Headers to a destination the receiver chose.
	HTTPClient *http.Client

	// TimestampHeader, when set, names a header carrying the send time in Unix
	// seconds, and the signature then covers "<timestamp>.<body>" rather than
	// the body alone — so a receiver can refuse a replayed request.
	// integration.WebhookReceiver verifies exactly this when its
	// TimestampHeaderKey names the same header. Default: empty, body-only
	// signing, which is what receivers built before this field expect.
	TimestampHeader string
}

// webhookRetryAfterCap bounds how long a receiver's Retry-After can hold a
// delivery goroutine between attempts.
const webhookRetryAfterCap = 30 * time.Second

// errCrossOriginRedirect is what the default redirect policy returns.
var errCrossOriginRedirect = errors.New("events: webhook redirect to another origin refused")

// Webhook returns a Handler that POSTs each received event as JSON to cfg.URL.
// Use it as a subscriber on a Bus:
//
//	bus.Subscribe(ctx, events.Subscription{
//	    Patterns: []string{"invoice.*", "order.*"},
//	    Handler:  events.Webhook(events.WebhookConfig{
//	        URL:    "https://hooks.example.com/receive",
//	        Secret: "whsec_abc123",
//	    }),
//	    DLQ: "webhook.failed",
//	})
//
// A 2xx answer delivers the event. A network error, 5xx, 408 or 429 is retried
// MaxRetries times and then returned as an ordinary error, so the
// subscription's own retries apply. Any other answer — a 401 after a rotated
// secret, a 404 after a moved endpoint — returns an error wrapping
// ErrPermanent, so the event reaches the subscription's DLQ at once. These used
// to return nil: the event was acknowledged as delivered and nothing was
// logged (audit EVT-2).
func Webhook(cfg WebhookConfig) Handler {
	client := webhookClient(cfg)

	return func(ctx context.Context, e Event) error {
		body, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("%w: webhook: marshal event: %w", ErrPermanent, err)
		}

		var lastErr error
		for attempt := 0; attempt <= cfg.MaxRetries; attempt++ {
			if attempt > 0 && !webhookSleep(ctx, webhookBackoff(attempt, lastErr)) {
				return fmt.Errorf("webhook: %w (last error: %w)", ctx.Err(), lastErr)
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body))
			if err != nil {
				return fmt.Errorf("%w: webhook: %w", ErrPermanent, err)
			}
			req.Header.Set("Content-Type", "application/json")
			if e.TraceID != "" {
				req.Header.Set("traceparent", e.TraceID)
			}
			for k, v := range cfg.Headers {
				req.Header.Set(k, v)
			}
			// Stamped per attempt, so a retry after a long backoff is not
			// refused by the receiver as stale.
			signed := body
			if cfg.TimestampHeader != "" {
				ts := strconv.FormatInt(time.Now().Unix(), 10)
				req.Header.Set(cfg.TimestampHeader, ts)
				signed = make([]byte, 0, len(ts)+1+len(body))
				signed = append(signed, ts...)
				signed = append(signed, '.')
				signed = append(signed, body...)
			}
			if cfg.Secret != "" {
				mac := hmac.New(sha256.New, []byte(cfg.Secret))
				mac.Write(signed)
				req.Header.Set("X-Webhook-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			}

			resp, err := client.Do(req)
			if err != nil {
				if errors.Is(err, errCrossOriginRedirect) {
					return fmt.Errorf("%w: %w", ErrPermanent, err)
				}
				lastErr = err
				if ctx.Err() != nil {
					return err
				}
				continue
			}
			resp.Body.Close()

			switch code := resp.StatusCode; {
			case code >= 200 && code < 300:
				return nil
			case code >= 500, code == http.StatusRequestTimeout, code == http.StatusTooManyRequests:
				lastErr = &webhookStatusError{code: code, retryAfter: resp.Header.Get("Retry-After")}
			default:
				return fmt.Errorf("%w: %w", ErrPermanent, &webhookStatusError{code: code})
			}
		}
		return lastErr
	}
}

// webhookStatusError is a non-2xx answer. retryAfter carries the raw header
// for the backoff between attempts.
type webhookStatusError struct {
	code       int
	retryAfter string
}

func (e *webhookStatusError) Error() string {
	return fmt.Sprintf("webhook: receiver responded %d", e.code)
}

// webhookClient builds the client every delivery from one Webhook shares.
func webhookClient(cfg WebhookConfig) *http.Client {
	client := &http.Client{}
	if cfg.HTTPClient != nil {
		*client = *cfg.HTTPClient
	}
	switch {
	case cfg.Timeout < 0:
		client.Timeout = 0
	case cfg.Timeout > 0:
		client.Timeout = cfg.Timeout
	case client.Timeout == 0:
		client.Timeout = 5 * time.Second
	}
	if client.CheckRedirect == nil {
		client.CheckRedirect = webhookSameOriginRedirect
	}
	return client
}

// webhookSameOriginRedirect follows a redirect only within the origin of the
// first request — the policy integration.Caller applies (audit EVT-3). Go strips
// Authorization and Cookie on a cross-domain hop but not custom headers, so
// following one sent the signature and every API key in Headers to wherever the
// receiver pointed, an internal address included.
func webhookSameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("events: webhook stopped after 10 redirects")
	}
	if len(via) == 0 || webhookSameOrigin(via[0].URL, req.URL) {
		return nil
	}
	return fmt.Errorf("%w: %s -> %s", errCrossOriginRedirect, via[0].URL.Redacted(), req.URL.Redacted())
}

func webhookSameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		webhookPort(a) == webhookPort(b)
}

func webhookPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// webhookBackoff is the pause before retry attempt n (1-based). A receiver's
// Retry-After wins, capped; otherwise jittered exponential from 100ms to 2s.
// Retries used to run back to back, so a receiver that was briefly down or
// rate-limiting was hit again within milliseconds (audit EVT-3).
func webhookBackoff(n int, lastErr error) time.Duration {
	var se *webhookStatusError
	if errors.As(lastErr, &se) && se.retryAfter != "" {
		if d, ok := parseRetryAfter(se.retryAfter, time.Now()); ok {
			return min(d, webhookRetryAfterCap)
		}
	}
	d := (100 * time.Millisecond) << min(n-1, 5)
	d = min(d, 2*time.Second)
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(d-half)+1))
}

// parseRetryAfter reads delta-seconds or an HTTP date. ok is false for a value
// that is neither.
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > int64(math.MaxInt64/time.Second) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	when, err := http.ParseTime(raw)
	if err != nil {
		return 0, false
	}
	return max(when.Sub(now), 0), true
}

// webhookSleep waits d or until ctx ends, reporting false for the latter.
func webhookSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

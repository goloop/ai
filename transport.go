package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Do sends an HTTP request using the configured client and headers, retrying
// transient responses (HTTP 429, 502, 503, 504 and 529) up to MaxRetries with
// jittered exponential backoff. A Retry-After header on the response is
// honored, capped at 30s. HTTP 500 is not retried, because driver requests are
// non-idempotent POSTs. The Options headers are applied first, then the
// per-call headers override them.
//
// On the final attempt the response is returned as-is even when its status is
// an error, so the caller can read the provider's error body (drivers check the
// status and call their own error parser). Do only returns a non-nil error for
// a transport-level failure (no response) or a canceled context. The caller
// owns the returned response body and must close it.
//
// Retries repeat the request, including non-idempotent POSTs. A transport error
// may occur after the server already accepted the request, so a retried POST
// can execute twice; use WithMaxRetries(0) to disable retrying when that is a
// concern.
func (o Options) Do(
	ctx context.Context,
	method, url string,
	body []byte,
	headers http.Header,
) (*http.Response, error) {
	// A directly constructed Options (not via NewOptions) may have a nil client
	// or a negative retry count; guard both so Do never panics or silently
	// returns (nil, nil) by skipping the loop entirely.
	client := o.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	maxRetries := o.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	var lastErr error
	var delay time.Duration

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		req, err := http.NewRequestWithContext(
			ctx, method, url, bytes.NewReader(body),
		)
		if err != nil {
			return nil, err
		}
		for k, vs := range o.Headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		for k, vs := range headers {
			req.Header[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
		}

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			delay = backoff(attempt + 1)
			continue
		}

		// Retry transient statuses while attempts remain. On the last
		// attempt, fall through and return the response so the caller can
		// read the error body.
		if attempt < maxRetries && isRetriable(resp.StatusCode) {
			delay = retryDelay(resp, attempt+1)
			drain(resp.Body)
			lastErr = &APIError{Status: resp.StatusCode}
			continue
		}

		return resp, nil
	}

	return nil, lastErr
}

// drainWait bounds the time spent reading a refused response before a retry.
const drainWait = 100 * time.Millisecond

// drain reads a refused response to its end and closes it. Reading the short
// error body lets the transport keep the connection for the retry in place of
// opening a new one. The read is bounded in size and in time: a long or slow
// body is not worth waiting for, and the retry then opens a new connection.
func drain(body io.ReadCloser) {
	// The timer can be in Close when the read returns. Wait for that
	// call to finish before retrying, without closing the body again.
	closeBody := sync.OnceFunc(func() { body.Close() })
	timer := time.AfterFunc(drainWait, closeBody)
	_, _ = io.CopyN(io.Discard, body, 64<<10)
	timer.Stop()
	closeBody()
}

// isRetriable reports whether an HTTP status is worth retrying: rate limiting,
// gateway/availability errors and Anthropic's 529 overloaded status. Other 5xx
// (for example 501 Not Implemented) are not transient and are not retried.
func isRetriable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, // 429
		http.StatusBadGateway,         // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout,     // 504
		529:                           // Anthropic: overloaded
		return true
	default:
		// 500 is deliberately not retried: driver requests are
		// non-idempotent POSTs, and a 500 may mean the provider already did
		// the work (and charged for it) before failing to respond.
		return false
	}
}

// retryDelay returns the delay before the next attempt. It honors a Retry-After
// header (delta-seconds or an HTTP date), capped at 30s, and otherwise falls
// back to exponential backoff.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	const maxWait = 30 * time.Second
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
			return time.Duration(min(secs, int(maxWait/time.Second))) * time.Second
		}
		if t, err := http.ParseTime(ra); err == nil {
			d := time.Until(t)
			if d < 0 {
				d = 0
			}
			return min(d, maxWait)
		}
	}
	return backoff(attempt)
}

// backoff returns the delay before retry attempt n (n >= 1): 250ms, 500ms,
// 1s, ... capped at 8s. The cap is applied before the shift to avoid
// overflowing the duration for large attempt counts.
func backoff(attempt int) time.Duration {
	d := 8 * time.Second
	if attempt <= 6 {
		if shifted := (250 * time.Millisecond) << (attempt - 1); shifted < d {
			d = shifted
		}
	}
	// Equal jitter (half fixed, half random) spreads retries out so many
	// clients that hit a 429 at once do not wake up in lockstep.
	return d/2 + rand.N(d/2+1)
}

// DoStream sends a streaming request with the retry policy of Do. The default
// transport applies WithTimeout while waiting for headers. The caller context
// controls body consumption. A supplied HTTP client retains its timeout.
func (o Options) DoStream(ctx context.Context, method, url string, body []byte, headers http.Header) (*http.Response, error) {
	if o.HTTPClient == o.defaultClient && o.streamClient != nil {
		o.HTTPClient = o.streamClient
	}
	return o.Do(ctx, method, url, body, headers)
}

// ReadResponse reads a buffered provider response with a 64 MiB limit.
func ReadResponse(r io.Reader) ([]byte, error) {
	const limit = 64 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if len(data) > limit {
		return nil, errors.New("provider response exceeds 64 MiB")
	}
	return data, err
}

package httpapi

// Errors from a node's RPC, sorted by what they say about the thing asked.
//
// An abciError is the chain answering: the realm has no Render, the package
// does not exist, the path is invalid. Asking again gets the same answer.
//
// Everything else (an HTTP 429 or 5xx from the RPC or a proxy in front of it,
// a timeout, a refused connection, a body that is not JSON) says nothing about
// the realm, only that the question did not get through. A measurement must
// not conclude anything from it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// abciError is the node's own error in ResponseBase.Error: a definitive answer.
type abciError struct {
	Err any
	Log string
}

func (e *abciError) Error() string { return fmt.Sprintf("abci error: %v (%s)", e.Err, e.Log) }

// rpcStatusError is a non-2xx HTTP answer from the RPC endpoint.
type rpcStatusError struct {
	Status     int
	RetryAfter time.Duration // 0 when the server did not say
	Body       string
}

func (e *rpcStatusError) Error() string {
	s := fmt.Sprintf("rpc http %d", e.Status)
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	if e.Body != "" {
		s += ": " + e.Body
	}
	return s
}

func newRPCStatusError(resp *http.Response, body []byte) error {
	b := strings.TrimSpace(string(body))
	if len(b) > 200 {
		b = b[:200] + "…"
	}
	return &rpcStatusError{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), Body: b}
}

// parseRetryAfter reads delta-seconds or an HTTP date; 0 when absent or bad.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// isDefinitive reports whether err is the chain's answer about the thing
// queried, as opposed to the query not getting through.
func isDefinitive(err error) bool {
	var ae *abciError
	return errors.As(err, &ae)
}

// Retry policy for measurement probes. Variables so tests run without sleeping.
var (
	probeAttempts      = 4                      // 1 try + 3 retries
	probeBackoffBase   = 500 * time.Millisecond // 0.5s, 1s, 2s
	probeBackoffMax    = 8 * time.Second
	probeRetryAfterMax = 30 * time.Second // a Retry-After above this is capped
)

// probeDelay is the wait before retry number n (1-based) after err.
func probeDelay(n int, err error) time.Duration {
	d := probeBackoffBase << (n - 1)
	if d > probeBackoffMax || d <= 0 {
		d = probeBackoffMax
	}
	var se *rpcStatusError
	if errors.As(err, &se) && se.RetryAfter > 0 {
		d = min(se.RetryAfter, probeRetryAfterMax)
	}
	return d
}

// withRetry calls f until it succeeds, fails definitively, or runs out of
// attempts or context. The last error is returned; the caller tells
// definitive from transient with isDefinitive.
func withRetry[T any](ctx context.Context, f func() (T, error)) (T, error) {
	var zero T
	var err error
	for n := 1; ; n++ {
		var v T
		v, err = f()
		if err == nil {
			return v, nil
		}
		if isDefinitive(err) || n >= probeAttempts || ctx.Err() != nil {
			return zero, err
		}
		t := time.NewTimer(probeDelay(n, err))
		select {
		case <-ctx.Done():
			t.Stop()
			return zero, err
		case <-t.C:
		}
	}
}

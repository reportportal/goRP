package gorp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
)

// defaultBreakerThreshold is the number of consecutive transient failures that opens the breaker of a
// Session, see WithBreakerThreshold.
const defaultBreakerThreshold = 3

// breakerEffect is what the result of a request does to the breaker.
type breakerEffect int

const (
	// breakerIgnore: the result says nothing about the server
	breakerIgnore breakerEffect = iota
	// breakerReset: the server answered
	breakerReset
	// breakerFailure: the server did not answer, or answered with a 5xx
	breakerFailure
)

// classifyResult decides what the result of a request of a session means for the breaker. ctx is the
// context the request was sent with.
//
//   - success, any 4xx (429 included), a 2xx that is not an API response, logs the server answered but
//     did not accept: the server answers, the breaker is reset;
//   - a 5xx (501 included: the reports don't get through either): a failure;
//   - no response for a reason that may pass (refused, reset, DNS, timeout, EOF): a failure;
//   - no response for a reason that repeats for certain (certificate, malformed request), an error
//     that is not a transport error (an attachment that can't be read), or the request was canceled
//     by the session itself: ignored.
func classifyResult(ctx context.Context, err error) breakerEffect {
	if err == nil {
		return breakerReset
	}
	var batchErr *LogBatchError
	if errors.As(err, &batchErr) {
		return breakerReset
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode >= http.StatusInternalServerError {
			return breakerFailure
		}
		return breakerReset
	}
	if ctx.Err() != nil {
		return breakerIgnore
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && retryableError(ctx, err) {
		return breakerFailure
	}
	return breakerIgnore
}

// breaker counts consecutive transient failures. It opens once and stays open: a session whose
// breaker opened stops reporting for good (see Session).
//
// "Consecutive" with several requests under way at a time (log batches): a result counts only if its
// request started after the last counted failure was seen. So one connection reset that fails four
// batches sent at the same time is one failure, and a success of a request that was sent before the
// failure doesn't hide it. A request takes the generation when it starts; every counted failure starts
// a new one, and only results of the current generation count.
type breaker struct {
	threshold int

	mu sync.Mutex
	// failures is the number of consecutive failures
	failures int
	// gen is the number of counted failures so far
	gen  uint64
	open bool
}

// generation is taken by a request when it starts, see record.
func (b *breaker) generation() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

// record counts the result of a request that took gen when it started and reports whether it opened
// the breaker. A threshold below 1 disables the breaker.
func (b *breaker) record(gen uint64, effect breakerEffect) bool {
	if b.threshold < 1 || effect == breakerIgnore {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open || gen != b.gen {
		return false
	}
	if effect == breakerReset {
		b.failures = 0
		return false
	}
	b.failures++
	b.gen++
	if b.failures >= b.threshold {
		b.open = true
		return true
	}
	return false
}

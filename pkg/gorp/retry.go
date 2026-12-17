package gorp

import (
	"context"
	"errors"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"time"
	"uuid"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

const (
	// retryMinWait is the pause before the first retry; every next one is twice as long, up to retryMaxWait
	retryMinWait = 500 * time.Millisecond
	retryMaxWait = 10 * time.Second
	// maxDrainBytes is how much of a failed response is read to keep its connection reusable
	maxDrainBytes = 64 << 10
)

// RetryPolicy says how a client repeats a failed request, see [WithRetry].
type RetryPolicy struct {
	// MaxRetries is the number of attempts after the first one. Zero or less: no retries.
	MaxRetries int
}

// WithRetry makes the client repeat a request that failed for a reason that may pass:
//
//   - a network error: the connection was refused or reset;
//   - HTTP 5xx, except 501 Not Implemented;
//   - HTTP 429 Too Many Requests.
//
// Other 4xx responses are never retried, the same request would fail the same way. The pause between
// attempts starts at 500 ms and doubles up to 10 s, with a random part. Retries stop as soon as the
// context of the call is done; the Timeout of the [http.Client] covers all attempts of a call.
// When all attempts fail the call returns the error of the last one.
//
// Only requests that are safe to repeat are retried:
//
//   - GET, PUT and DELETE, which includes finishing launches and test items;
//   - the start of a launch or a test item by [ReportingClient], because it carries a UUID chosen by
//     the client and the server stores a UUID only once. The client fills in the UUID when the request
//     has none. A start with rerun is not retried, the server chooses the UUID of a rerun itself;
//     neither is a raw start ([ReportingClient.StartLaunchRaw] etc.);
//   - no other POST. In particular logs are never sent twice: the server doesn't deduplicate them.
func WithRetry(policy RetryPolicy) Option {
	return func(o *clientOptions) {
		o.retry = retryPolicy{
			maxRetries: policy.MaxRetries,
			minWait:    retryMinWait,
			maxWait:    retryMaxWait,
		}
	}
}

type retryPolicy struct {
	maxRetries       int
	minWait, maxWait time.Duration
}

func (p retryPolicy) enabled() bool {
	return p.maxRetries > 0
}

// wait returns the pause before the retry that follows the given attempt (1 is the first attempt):
// a random value between a half and the whole of the exponential step, so that clients that failed
// together don't come back together.
func (p retryPolicy) wait(attempt int) time.Duration {
	step := min(p.minWait<<min(attempt-1, 20), p.maxWait)

	return step/2 + mathrand.N(step-step/2+1)
}

// httpClient returns the client both the Resty-based methods and the generated client send with:
// a copy of c whose transport retries. c itself, which may belong to the caller, is not modified.
func (p retryPolicy) httpClient(c *http.Client) *http.Client {
	if !p.enabled() {
		return c
	}

	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	retrying := *c
	retrying.Transport = &retryTransport{base: base, policy: p}

	return &retrying
}

// retryableStatus reports whether a response with the status may be different next time.
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		(code >= http.StatusInternalServerError && code != http.StatusNotImplemented)
}

// retryableError reports whether an error of sending a request (no response) may pass. A rejected token
// request (password grant) comes as an [*HTTPError] from the OAuth2 transport: it is judged by its status
// like any response, so wrong credentials are not sent again.
func retryableError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		return retryableStatus(httpErr.StatusCode)
	}
	return true
}

// replayableStartKey marks the context of a start request that carries a client UUID, see [withStartUUID].
type replayableStartKey struct{}

// retryTransport repeats requests that are safe to repeat, see [WithRetry].
type retryTransport struct {
	base   http.RoundTripper
	policy retryPolicy
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !replayable(req) {
		return t.base.RoundTrip(req)
	}

	ctx := req.Context()
	for attempt := 1; ; attempt++ {
		attemptReq := req
		if attempt > 1 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attemptReq = req.Clone(ctx)
			attemptReq.Body = body
		}

		resp, err := t.base.RoundTrip(attemptReq)
		if attempt > t.policy.maxRetries {
			return resp, err
		}
		if err != nil && !retryableError(ctx, err) ||
			err == nil && !retryableStatus(resp.StatusCode) {
			return resp, err
		}

		if resp != nil {
			_, _ = io.CopyN(io.Discard, resp.Body, maxDrainBytes)
			_ = resp.Body.Close()
		}
		if sleepErr := sleep(ctx, t.policy.wait(attempt)); sleepErr != nil {
			return nil, errors.Join(sleepErr, err)
		}
	}
}

// replayable reports whether the transport may send the request again: the method is idempotent or the
// request is a start marked with replayableStartKey, and the body, if any, can be read once more.
func replayable(req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
	case http.MethodPost:
		if req.Context().Value(replayableStartKey{}) == nil {
			return false
		}
	default:
		return false
	}

	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// withStartUUID prepares a request that starts a launch or a test item for retries: a typed request
// gets a client UUID, in a copy if it has none, and the context is marked so that [retryTransport] may
// send it again. A rerun, whose UUID the server chooses, and a raw body are returned unchanged.
func withStartUUID(ctx context.Context, body any) (context.Context, any) {
	switch rq := body.(type) {
	case *openapi.StartLaunchRQ:
		if rq != nil && !rq.GetRerun() {
			return context.WithValue(ctx, replayableStartKey{}, true), copyWithUUID(rq)
		}
	case *openapi.StartTestItemRQ:
		if rq != nil {
			return context.WithValue(ctx, replayableStartKey{}, true), copyWithUUID(rq)
		}
	}

	return ctx, body
}

// copyWithUUID returns rq if it has a UUID, otherwise a copy of it with a new one.
func copyWithUUID[T any, P interface {
	*T
	GetUuid() string
	SetUuid(v string)
}](rq P,
) P {
	if rq.GetUuid() != "" {
		return rq
	}
	c := P(new(T))
	*c = *rq
	c.SetUuid(uuid.NewV4().String())

	return c
}

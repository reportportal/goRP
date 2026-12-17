package gorp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// retryWaits is WithRetry with other pauses, which the public API doesn't offer
func retryWaits(maxRetries int, minWait, maxWait time.Duration) Option {
	return func(o *clientOptions) {
		o.retry = retryPolicy{maxRetries: maxRetries, minWait: minWait, maxWait: maxWait}
	}
}

// fastRetry keeps the tests quick: the pauses are a few milliseconds
func fastRetry(maxRetries int) Option {
	return retryWaits(maxRetries, time.Millisecond, 5*time.Millisecond)
}

type seenRequest struct {
	method string
	path   string
	body   string
}

// flakyServer answers with the given statuses in turn, then with 200, and records the requests.
// The status 0 stands for a broken connection: the server closes it without a response.
type flakyServer struct {
	*httptest.Server

	mu       sync.Mutex
	statuses []int
	requests []seenRequest
}

func newFlakyServer(t *testing.T, statuses ...int) *flakyServer {
	t.Helper()

	s := &flakyServer{statuses: statuses}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		s.mu.Lock()
		s.requests = append(
			s.requests,
			seenRequest{method: r.Method, path: r.URL.Path, body: string(body)},
		)
		status := http.StatusOK
		if len(s.statuses) > 0 {
			status, s.statuses = s.statuses[0], s.statuses[1:]
		}
		s.mu.Unlock()

		if status == 0 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status < http.StatusMultipleChoices {
			_, _ = w.Write([]byte(`{"id":"server-id","content":[],"page":{"totalPages":1}}`))
		} else {
			_, _ = fmt.Fprintf(w, `{"errorCode":%d,"message":"failed"}`, status*10)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *flakyServer) seen() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]seenRequest(nil), s.requests...)
}

func (s *flakyServer) reporting(t *testing.T, opts ...Option) *ReportingClient {
	t.Helper()

	return NewReportingClient(s.URL, "prj", WithApiKeyAuth(t.Context(), "key"), opts...)
}

func (s *flakyServer) client(t *testing.T, opts ...Option) *Client {
	t.Helper()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)

	return NewClient(u, WithApiKeyAuth(t.Context(), "key"), opts...)
}

var uuidV4 = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
)

func bodyUUID(t *testing.T, body string) string {
	t.Helper()
	var parsed struct {
		UUID string `json:"uuid"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed), body)

	return parsed.UUID
}

// Both clients send through the same retrying transport
func TestRetryGet(t *testing.T) {
	t.Parallel()

	srv := newFlakyServer(t, http.StatusServiceUnavailable, 0)
	_, err := srv.client(t, fastRetry(3)).
		GetLaunchesByFilterString(t.Context(), "prj", "filter.eq.name=x")
	require.NoError(t, err)
	assert.Len(t, srv.seen(), 3)

	srv = newFlakyServer(t, http.StatusServiceUnavailable, http.StatusBadGateway)
	_, _, err = srv.client(t, fastRetry(3)).
		LaunchAPI.GetProjectLaunches(t.Context(), "prj").
		Execute()
	require.NoError(t, err)
	assert.Len(t, srv.seen(), 3)

	// off by default, and a policy without retries is the same as none
	for _, opts := range [][]Option{nil, {WithRetry(RetryPolicy{})}} {
		srv = newFlakyServer(t, http.StatusServiceUnavailable)
		_, err = srv.client(t, opts...).GetLaunchesByFilterString(t.Context(), "prj", "")
		require.Error(t, err)
		assert.Len(t, srv.seen(), 1)
	}
}

func TestRetryStatuses(t *testing.T) {
	t.Parallel()

	tests := map[int]bool{
		http.StatusBadRequest:          false,
		http.StatusUnauthorized:        false,
		http.StatusNotFound:            false,
		http.StatusConflict:            false,
		http.StatusTooManyRequests:     true,
		http.StatusInternalServerError: true,
		http.StatusNotImplemented:      false,
		http.StatusBadGateway:          true,
		http.StatusServiceUnavailable:  true,
		http.StatusGatewayTimeout:      true,
	}
	for status, retried := range tests {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			srv := newFlakyServer(t, status)
			_, err := srv.reporting(t, fastRetry(2)).
				FinishLaunch(t.Context(), "l1", &openapi.FinishExecutionRQ{})
			if retried {
				require.NoError(t, err)
				assert.Len(t, srv.seen(), 2)

				return
			}
			var httpErr *HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, status, httpErr.StatusCode)
			assert.Len(t, srv.seen(), 1)
		})
	}
}

// When every attempt fails the caller gets the error of the last response, after MaxRetries+1 attempts
func TestRetryExhausted(t *testing.T) {
	t.Parallel()

	srv := newFlakyServer(
		t,
		http.StatusServiceUnavailable,
		http.StatusServiceUnavailable,
		http.StatusBadGateway,
	)
	_, err := srv.client(t, fastRetry(2)).GetLaunchesByFilterString(t.Context(), "prj", "")
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusBadGateway, httpErr.StatusCode)
	assert.JSONEq(t, `{"errorCode":5020,"message":"failed"}`, httpErr.Response)
	assert.Len(t, srv.seen(), 3)

	// nobody listens: the error is the network one
	srv = newFlakyServer(t)
	srv.Close()
	_, err = srv.reporting(t, fastRetry(2)).
		FinishLaunch(t.Context(), "l1", &openapi.FinishExecutionRQ{})
	require.Error(t, err)
	assert.NotErrorAs(t, err, &httpErr)
}

// A finish (PUT) is repeated with the same body: net/http sets Request.GetBody for Resty's buffered body
func TestRetryFinishRepeatsBody(t *testing.T) {
	t.Parallel()

	srv := newFlakyServer(t, http.StatusInternalServerError, 0)
	_, err := srv.reporting(t, fastRetry(3)).
		FinishTest(t.Context(), "item-1", &openapi.FinishTestItemRQ{
			LaunchUuid: "launch-1",
			Status:     Statuses.Passed.Ptr(),
			EndTime:    time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
		})
	require.NoError(t, err)

	seen := srv.seen()
	require.Len(t, seen, 3)
	for _, rq := range seen {
		assert.Equal(t, http.MethodPut, rq.method)
		assert.Equal(t, "/api/v2/prj/item/item-1", rq.path)
		assert.Equal(t, seen[0].body, rq.body)
	}
	assert.Contains(t, seen[0].body, `"launchUuid":"launch-1"`)
}

func TestRetryStartGetsClientUUID(t *testing.T) {
	t.Parallel()

	const callersUUID = "7b1c0d5e-3f3a-4a57-9a51-0d4a54e3c9b1"
	// a start returns the UUID of the caller's request afterwards, which must stay as it was
	starts := map[string]func(c *ReportingClient, id string) (string, error){
		"launch": func(c *ReportingClient, id string) (string, error) {
			rq := &openapi.StartLaunchRQ{Name: "n", Uuid: id}
			_, err := c.StartLaunch(t.Context(), rq)
			return rq.Uuid, err
		},
		"root item": func(c *ReportingClient, id string) (string, error) {
			rq := &openapi.StartTestItemRQ{Name: "n", Uuid: id}
			_, err := c.StartTest(t.Context(), rq)
			return rq.Uuid, err
		},
		"child item": func(c *ReportingClient, id string) (string, error) {
			rq := &openapi.StartTestItemRQ{Name: "n", Uuid: id}
			_, err := c.StartChildTest(t.Context(), "parent", rq)
			return rq.Uuid, err
		},
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// a lost response, then an error, then success
			srv := newFlakyServer(t, 0, http.StatusBadGateway)
			callers, err := start(srv.reporting(t, fastRetry(3)), "")
			require.NoError(t, err)
			assert.Empty(t, callers)
			seen := srv.seen()
			require.Len(t, seen, 3)
			assert.Regexp(t, uuidV4, bodyUUID(t, seen[0].body))
			for _, rq := range seen {
				assert.Equal(t, http.MethodPost, rq.method)
				assert.Equal(t, seen[0].body, rq.body, "every attempt must carry the same UUID")
			}

			// the caller's UUID is kept
			srv = newFlakyServer(t, http.StatusServiceUnavailable)
			_, err = start(srv.reporting(t, fastRetry(1)), callersUUID)
			require.NoError(t, err)
			seen = srv.seen()
			require.Len(t, seen, 2)
			assert.Equal(t, callersUUID, bodyUUID(t, seen[1].body))

			// without retries nothing is added to the request
			srv = newFlakyServer(t)
			_, err = start(srv.reporting(t), "")
			require.NoError(t, err)
			assert.Empty(t, bodyUUID(t, srv.seen()[0].body))
		})
	}
}

// What the server can't recognize as a copy is sent once
func TestRetryNotForUnsafeRequests(t *testing.T) {
	t.Parallel()

	const id = `"uuid":"7b1c0d5e-3f3a-4a57-9a51-0d4a54e3c9b1"`
	message := &openapi.SaveLogRQ{Message: openapi.PtrString("m")}
	calls := map[string]func(c *ReportingClient) error{
		"rerun": func(c *ReportingClient) error {
			_, err := c.StartLaunch(
				t.Context(),
				&openapi.StartLaunchRQ{Name: "n", Rerun: openapi.PtrBool(true)},
			)
			return err
		},
		"raw launch with uuid": func(c *ReportingClient) error {
			_, err := c.StartLaunchRaw(t.Context(), json.RawMessage(`{"name":"n",`+id+`}`))
			return err
		},
		"raw item with uuid": func(c *ReportingClient) error {
			_, err := c.StartTestRaw(t.Context(), json.RawMessage(`{"name":"n",`+id+`}`))
			return err
		},
		"raw child item with uuid": func(c *ReportingClient) error {
			_, err := c.StartChildTestRaw(
				t.Context(),
				"parent",
				json.RawMessage(`{"name":"n",`+id+`}`),
			)
			return err
		},
		"log": func(c *ReportingClient) error {
			_, err := c.SaveLog(t.Context(), message)
			return err
		},
		"log batch": func(c *ReportingClient) error {
			_, err := c.SaveLogs(t.Context(), message, message)
			return err
		},
		"log with attachment": func(c *ReportingClient) error {
			_, err := c.SaveLogMultipart(t.Context(), []*openapi.SaveLogRQ{message}, []Multipart{
				&ReaderMultipart{
					ContentType: "text/plain",
					FileName:    "a.txt",
					Reader:      strings.NewReader("a"),
				},
			})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := newFlakyServer(t, http.StatusServiceUnavailable)
			err := call(srv.reporting(t, fastRetry(3)))

			var httpErr *HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusServiceUnavailable, httpErr.StatusCode)
			assert.Len(t, srv.seen(), 1)
		})
	}

	// a POST of the generated client and of the launch helpers
	srv := newFlakyServer(t, http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	client := srv.client(t, fastRetry(3))
	_, _, err := client.LaunchAPI.MergeLaunchesOldUuid1(t.Context(), "prj").
		ComEpamReportportalBaseReportingMergeLaunchesRQ(openapi.MergeLaunchesRQ{}).
		Execute()
	require.Error(t, err)
	_, err = client.MergeLaunches(t.Context(), "prj", &openapi.MergeLaunchesRQ{})
	require.Error(t, err)
	assert.Len(t, srv.seen(), 2)
}

func TestRetryStopsWhenContextIsDone(t *testing.T) {
	t.Parallel()

	srv := newFlakyServer(t, http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)

	started := time.Now()
	_, err := srv.reporting(t, retryWaits(5, time.Minute, time.Minute)).
		FinishLaunch(ctx, "l1", &openapi.FinishExecutionRQ{})

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(started), 10*time.Second, "the pause must end with the context")
	assert.Len(t, srv.seen(), 1)
}

// http.Client.Timeout is one deadline for all attempts of a call, pauses included
func TestRetryWithinHTTPClientTimeout(t *testing.T) {
	t.Parallel()

	srv := newFlakyServer(
		t,
		http.StatusServiceUnavailable,
		http.StatusServiceUnavailable,
		http.StatusServiceUnavailable,
	)
	ctx := context.WithValue(
		t.Context(),
		oauth2.HTTPClient,
		&http.Client{Timeout: 300 * time.Millisecond},
	)
	client := NewReportingClient(
		srv.URL,
		"prj",
		WithApiKeyAuth(ctx, "key"),
		retryWaits(5, time.Second, time.Second),
	)

	started := time.Now()
	_, err := client.FinishLaunch(t.Context(), "l1", &openapi.FinishExecutionRQ{})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Len(t, srv.seen(), 1)
}

// The caller's http.Client is not modified: the retrying transport goes to a copy
func TestRetryHTTPClientIsCopied(t *testing.T) {
	t.Parallel()

	original := &http.Client{Timeout: time.Second}
	retrying := retryPolicy{maxRetries: 1}.httpClient(original)

	assert.NotSame(t, original, retrying)
	assert.Nil(t, original.Transport)
	assert.Equal(t, time.Second, retrying.Timeout)
	assert.IsType(t, &retryTransport{}, retrying.Transport)
	assert.Same(t, original, retryPolicy{}.httpClient(original))
}

func TestRetryWait(t *testing.T) {
	t.Parallel()

	policy := retryPolicy{maxRetries: 10, minWait: retryMinWait, maxWait: retryMaxWait}
	steps := []time.Duration{
		500 * time.Millisecond,
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		10 * time.Second,
	}
	for i, step := range steps {
		seen := map[time.Duration]bool{}
		for range 200 {
			d := policy.wait(i + 1)
			require.GreaterOrEqual(t, d, step/2, "attempt %d", i+1)
			require.LessOrEqual(t, d, step, "attempt %d", i+1)
			seen[d] = true
		}
		assert.Greater(t, len(seen), 100, "the pause must be random")
	}
	// far attempts don't overflow
	assert.LessOrEqual(t, policy.wait(5000), retryMaxWait)
	assert.GreaterOrEqual(t, policy.wait(5000), retryMaxWait/2)
}

// A rejected token request is not sent again: wrong credentials stay wrong, and repeating them may lock
// the account. A token request that meets a 503 is retried like any other request.
func TestRetryTokenRequest(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		statuses []int
		wantErr  bool
		want     int
	}{
		{name: "rejected credentials", statuses: []int{http.StatusUnauthorized}, wantErr: true, want: 1},
		{name: "unavailable token endpoint", statuses: []int{http.StatusServiceUnavailable}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			tokenCalls := 0
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/uat/sso/oauth/token" {
						mu.Lock()
						n := tokenCalls
						tokenCalls++
						mu.Unlock()
						if n < len(tc.statuses) {
							w.WriteHeader(tc.statuses[n])
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.Write(
							[]byte(`{"access_token":"t","token_type":"bearer","expires_in":3600}`),
						)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.Write([]byte(`{"content":[],"page":{}}`))
				}),
			)
			t.Cleanup(srv.Close)
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			config := &oauth2.Config{
				ClientID: "ui",
				// one style, else the oauth2 package itself tries both after a rejection
				Endpoint: oauth2.Endpoint{
					TokenURL:  srv.URL + "/uat/sso/oauth/token",
					AuthStyle: oauth2.AuthStyleInHeader,
				},
			}
			_, err = NewClient(
				u,
				WithPasswordOwnerGrantAuth(t.Context(), config, "user", "pw"),
				fastRetry(2),
			).
				GetLaunchesByFilterString(t.Context(), "prj", "")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.want, tokenCalls)
		})
	}
}

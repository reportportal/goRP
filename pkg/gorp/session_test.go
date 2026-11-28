package gorp

import (
	"context"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// urlError is what a request gets when the server refuses the connection.
var urlError = url.Error{
	Op:  "Post",
	URL: "http://rp/api",
	Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
}

func itemRQ(name string) *openapi.StartTestItemRQ {
	return &openapi.StartTestItemRQ{
		Name:      name,
		StartTime: time.Now(),
		Type:      string(TestItemTypes.Step),
	}
}

func finishRQ(status Status) *openapi.FinishTestItemRQ {
	return &openapi.FinishTestItemRQ{EndTime: time.Now(), Status: status.Ptr()}
}

func logRQ(msg string) *openapi.SaveLogRQ {
	return &openapi.SaveLogRQ{
		Time:    time.Now(),
		Message: openapi.PtrString(msg),
		Level:   openapi.PtrString(LogLevelInfo),
	}
}

func launchRQ(name string) *openapi.StartLaunchRQ {
	return &openapi.StartLaunchRQ{Name: name, StartTime: time.Now()}
}

func finishLaunchRQ(status Status) *openapi.FinishExecutionRQ {
	return &openapi.FinishExecutionRQ{EndTime: time.Now(), Status: status.Ptr()}
}

// sessionNoTimer keeps the log batcher of a session from sending on its own.
var sessionNoTimer = WithLogBatching(LogBatcherOptions{FlushInterval: -1})

// requireStopped checks that no goroutine of the session is left: the worker, the flush timer of the
// batcher and its requests.
func requireStopped(t *testing.T, s *Session) {
	t.Helper()
	select {
	case <-s.workerDone:
	default:
		t.Fatal("the worker of the session is still running")
	}
	select {
	case <-s.batcher.stopped:
	default:
		t.Fatal("the flush timer of the batcher is still running")
	}
	s.batcher.mu.Lock()
	defer s.batcher.mu.Unlock()
	assert.Empty(t, s.batcher.unfinished, "log requests under way")
}

func TestSession_TreeQueuedWithoutWaiting(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t))

	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)

	suite := l.StartItem(nil, itemRQ("suite"))
	suite.Log(logRQ("suite log"))
	var tests []*Item
	for i := range 3 {
		test := l.StartItem(suite, itemRQ(fmt.Sprintf("test-%d", i)))
		step := l.StartItem(test, itemRQ(fmt.Sprintf("step-%d", i)))
		step.Log(logRQ(fmt.Sprintf("step log %d", i)))
		step.Finish(finishRQ(Statuses.Passed))
		test.Log(logRQ(fmt.Sprintf("test log %d", i)))
		test.Finish(finishRQ(Statuses.Failed))
		tests = append(tests, test)
	}
	suite.Finish(finishRQ(Statuses.Failed))
	l.Log(logRQ("launch log"))

	rs, err := l.Finish(t.Context(), finishLaunchRQ(Statuses.Failed))
	require.NoError(t, err)
	assert.Equal(t, "http://rp/ui/1", rs.GetLink())
	requireStopped(t, s)

	starts := rp.startedItems()
	require.Len(t, starts, 7)
	parents := map[string]string{}
	for _, st := range starts {
		parents[st.Name] = st.Parent
		assert.Equal(t, l.UUID(), st.Body["launchUuid"])
	}
	assert.Empty(t, parents["suite"])
	for i, test := range tests {
		assert.Equal(t, suite.UUID(), parents[fmt.Sprintf("test-%d", i)])
		assert.Equal(t, test.UUID(), parents[fmt.Sprintf("step-%d", i)])
	}

	// children are finished before their parents, the order of the calls
	finishes := rp.finishedItems()
	require.Len(t, finishes, 7)
	assert.Equal(t, suite.UUID(), finishes[6].UUID)
	for i, test := range tests {
		assert.Equal(t, test.UUID(), finishes[2*i+1].UUID)
	}

	logs := rp.savedLogs()
	require.Len(t, logs, 8)
	byMessage := map[string]map[string]any{}
	for _, lg := range logs {
		byMessage[lg["message"].(string)] = lg
		assert.Equal(t, l.UUID(), lg["launchUuid"])
	}
	assert.Equal(t, suite.UUID(), byMessage["suite log"]["itemUuid"])
	assert.Equal(t, tests[1].UUID(), byMessage["test log 1"]["itemUuid"])
	assert.NotContains(t, byMessage["launch log"], "itemUuid")

	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "FAILED", rp.launchFinished()[0]["status"])
}

func TestSession_ConcurrentUse(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))

	const workers = 50
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			test := l.StartItem(suite, itemRQ(fmt.Sprintf("test-%d", i)))
			step := l.StartItem(test, itemRQ(fmt.Sprintf("step-%d", i)))
			step.Log(logRQ(fmt.Sprintf("log %d", i)))
			if i%10 == 0 {
				assert.NoError(t, step.Wait(t.Context()))
				assert.NoError(t, s.Flush(t.Context()))
			}
			step.Finish(finishRQ(Statuses.Passed))
			test.Finish(finishRQ(Statuses.Passed))
		})
	}
	wg.Wait()
	suite.Finish(finishRQ(Statuses.Passed))

	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)
	requireStopped(t, s)

	starts, finishes, _ := rp.requests()
	assert.Equal(t, 1+2*workers, starts)
	assert.Equal(t, 1+2*workers, finishes)
	assert.Len(t, rp.savedLogs(), workers)

	// per subtree: the step is finished before its test
	finished := map[string]int{}
	for i, f := range rp.finishedItems() {
		finished[f.UUID] = i
	}
	byName := map[string]fakeStart{}
	for _, st := range rp.startedItems() {
		byName[st.Name] = st
	}
	for i := range workers {
		step, test := byName[fmt.Sprintf("step-%d", i)], byName[fmt.Sprintf("test-%d", i)]
		assert.Less(t, finished[step.UUID], finished[test.UUID])
		assert.Equal(t, test.UUID, step.Parent)
	}
	assert.Equal(t, 2*workers, finished[suite.UUID()], "the suite is finished last")
}

func TestSession_FailedStartSkipsDescendants(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onStart = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "bad" {
			return failWith(http.StatusBadRequest)(w, r, body)
		}
		return false
	}
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)

	bad := l.StartItem(nil, itemRQ("bad"))
	child := l.StartItem(bad, itemRQ("child"))
	grandchild := l.StartItem(child, itemRQ("grandchild"))
	grandchild.Log(logRQ("lost"))
	grandchild.Finish(finishRQ(Statuses.Passed))
	child.Finish(finishRQ(Statuses.Passed))
	bad.Log(logRQ("lost too"))
	bad.Finish(finishRQ(Statuses.Passed))
	good := l.StartItem(nil, itemRQ("good"))
	good.Finish(finishRQ(Statuses.Passed))

	var httpErr *HTTPError
	require.ErrorAs(t, bad.Wait(t.Context()), &httpErr)
	assert.Equal(t, http.StatusBadRequest, httpErr.StatusCode)
	require.ErrorIs(t, child.Wait(t.Context()), ErrNotStarted)
	require.ErrorAs(t, grandchild.Wait(t.Context()), &httpErr, "ErrNotStarted wraps the cause")
	require.NoError(t, good.Wait(t.Context()))

	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.Error(t, err)
	require.NotErrorIs(
		t,
		err,
		ErrLaunchNotFinished,
		"a 400 doesn't keep the launch from being finished",
	)
	require.ErrorIs(t, err, ErrNotStarted)
	assert.Contains(t, err.Error(), `start item "bad"`)
	assert.Contains(t, err.Error(), `log of item "grandchild"`)
	assert.Contains(t, err.Error(), `finish item "child"`)

	starts := rp.startedItems()
	require.Len(t, starts, 1)
	assert.Equal(t, "good", starts[0].Name)
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1)
	assert.Equal(t, good.UUID(), finishes[0].UUID)
	assert.Empty(t, rp.savedLogs())
	require.Len(t, rp.launchFinished(), 1)

	// bad, child, grandchild starts, grandchild log + finish, child finish, bad log + finish
	assert.Len(t, handled.all(), 8)
	notStarted := 0
	for _, e := range handled.all() {
		if errors.Is(e, ErrNotStarted) {
			notStarted++
		}
	}
	assert.Equal(t, 7, notStarted)
}

func TestSession_BreakerOpensAfterTransientFailures(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	var down atomic.Bool
	down.Store(true)
	dead := func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if down.Load() {
			return failWith(http.StatusServiceUnavailable)(w, r, body)
		}
		return false
	}
	rp.onStart, rp.onFinish, rp.onLaunchFinish = dead, dead, dead
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)

	suite := l.StartItem(nil, itemRQ("suite"))
	var tests []*Item
	for i := range 5 {
		test := l.StartItem(nil, itemRQ(fmt.Sprintf("root-%d", i)))
		test.Log(logRQ("x"))
		test.Finish(finishRQ(Statuses.Passed))
		tests = append(tests, test)
	}
	require.ErrorIs(
		t,
		tests[4].Wait(t.Context()),
		ErrBreakerOpen,
		"dropped after the breaker opened",
	)
	<-s.workerDone

	// suite, root-0 and root-1 were sent and failed: 3 in a row
	require.ErrorIs(t, s.Flush(t.Context()), ErrBreakerOpen)
	require.ErrorIs(t, s.Flush(t.Context()), ErrBreakerOpen, "every Flush after the trip fails")

	// later calls do nothing
	later := l.StartItem(suite, itemRQ("later"))
	require.ErrorIs(t, later.Wait(t.Context()), ErrBreakerOpen)
	later.Finish(finishRQ(Statuses.Passed))
	l.Log(logRQ("later"))

	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrLaunchNotFinished)
	require.ErrorIs(t, err, ErrBreakerOpen)
	assert.Contains(t, err.Error(), "reporting operations and 0 logs were not sent")
	assert.Empty(t, rp.launchFinished(), "no normal finish with the breaker open")

	var breakerErrs int
	for _, e := range handled.all() {
		if errors.Is(e, ErrBreakerOpen) {
			breakerErrs++
			var httpErr *HTTPError
			require.ErrorAs(t, e, &httpErr, "the last cause is kept")
		}
	}
	assert.Equal(t, 1, breakerErrs, "the trip is reported once")

	// Abort against a server that is still down: as many requests as the breaker threshold, then it
	// gives up
	var abortRequests atomic.Int32
	rp.set(func() {
		rp.onFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
			abortRequests.Add(1)
			return dead(w, r, body)
		}
	})
	err = l.Abort(t.Context(), Statuses.Stopped, time.Now())
	require.ErrorIs(t, err, ErrLaunchNotFinished)
	assert.EqualValues(t, 3, abortRequests.Load())
	assert.Empty(t, rp.launchFinished())

	// the server is back: the items that may have been stored are finished, innermost first, then the launch
	down.Store(false)
	require.NoError(t, l.Abort(t.Context(), Statuses.Stopped, time.Now()))
	finishes := rp.finishedItems()
	require.Len(t, finishes, 3, "suite, root-0 and root-1 got no answer, so they may exist")
	assert.Equal(t, tests[1].UUID(), finishes[0].UUID, "the latest start first")
	for _, f := range finishes {
		assert.Equal(t, "STOPPED", f.Status)
	}
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "STOPPED", rp.launchFinished()[0]["status"])
	requireStopped(t, s)

	require.NoError(
		t,
		l.Abort(t.Context(), Statuses.Stopped, time.Now()),
		"a second Abort has nothing to do",
	)
	assert.Len(t, rp.launchFinished(), 1)
}

func TestSession_BreakerCountsOnlyTransientFailuresInARow(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	// 500, 400, 500, 500: a 4xx is an answer, it resets the count
	statuses := []int{500, 400, 500, 500}
	var n atomic.Int32
	rp.onStart = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if i := int(n.Add(1)) - 1; i < len(statuses) {
			return failWith(statuses[i])(w, r, body)
		}
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	for i := range len(statuses) {
		l.StartItem(nil, itemRQ(fmt.Sprintf("item-%d", i)))
	}
	// a log the server rejects inside a 201 is an answer too
	l.Log(logRQ("bad log"))
	err = s.Flush(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrBreakerOpen)
	var batchErr *LogBatchError
	require.ErrorAs(t, err, &batchErr)

	last := l.StartItem(nil, itemRQ("last"))
	require.NoError(t, last.Wait(t.Context()), "the breaker is not open")
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)
}

func TestSession_BreakerCountsConcurrentBatchFailuresOnce(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	const inFlight = 4
	arrived := make(chan struct{}, inFlight)
	release := make(chan struct{})
	var failing atomic.Bool
	failing.Store(true)
	rp.onLog = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if !failing.Load() {
			return false
		}
		arrived <- struct{}{}
		<-release
		return failWith(http.StatusBadGateway)(w, r, body)
	}
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle), WithBreakerThreshold(2),
		WithLogBatching(LogBatcherOptions{MaxEntries: 1, MaxInFlight: inFlight, FlushInterval: -1}))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)

	for i := range inFlight {
		l.Log(logRQ(fmt.Sprintf("log %d", i)))
	}
	// all four batches are under way before any of them fails: one outage, not four
	for range inFlight {
		<-arrived
	}
	close(release)
	err = s.Flush(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrBreakerOpen)
	assert.Len(t, handled.all(), inFlight, "every failed batch is reported")

	// the next failure in a row opens it, observed in the goroutine of the request
	l.Log(logRQ("one more"))
	arrivedOne := make(chan struct{})
	go func() {
		<-arrived
		close(arrivedOne)
	}()
	<-arrivedOne
	select {
	case <-s.workerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the session didn't stop after the breaker opened in a log request")
	}
	require.ErrorIs(t, s.Close(t.Context()), ErrBreakerOpen)
	requireStopped(t, s)
}

func TestSession_NoResponseCountsForTheBreaker(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	client := rp.client(t)
	rp.Close() // connection refused from here on

	s := NewSession(client, sessionNoTimer)
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	items := make([]*Item, 4)
	for i := range items {
		items[i] = l.StartItem(nil, itemRQ(fmt.Sprintf("item-%d", i)))
	}
	require.Error(t, items[0].Wait(t.Context()))
	require.NotErrorIs(t, items[0].Wait(t.Context()), ErrBreakerOpen)
	require.ErrorIs(t, items[3].Wait(t.Context()), ErrBreakerOpen)
	require.ErrorIs(t, s.Close(t.Context()), ErrBreakerOpen)
}

func TestSession_RetriedStartIsOneItem(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	var dropped atomic.Bool
	rp.onStart = func(w http.ResponseWriter, _ *http.Request, body map[string]any) bool {
		if body["name"] != "parent" || dropped.Swap(true) {
			return false
		}
		// the server stores the item, but the answer is lost
		rp.mu.Lock()
		rp.starts = append(
			rp.starts,
			fakeStart{UUID: body["uuid"].(string), Name: "parent", Body: body},
		)
		rp.answered[body["uuid"].(string)] = true
		rp.mu.Unlock()
		conn, _, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		_ = conn.Close()
		return true
	}
	s := NewSession(rp.client(t, WithRetry(RetryPolicy{MaxRetries: 2, MinWait: time.Millisecond})))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)

	parent := l.StartItem(nil, itemRQ("parent"))
	child := l.StartItem(parent, itemRQ("child"))
	require.NoError(t, child.Wait(t.Context()))
	require.NoError(t, s.Close(t.Context()))

	starts := rp.startedItems()
	require.Len(t, starts, 2)
	assert.Equal(t, parent.UUID(), starts[1].Parent)
}

func TestSession_FlushDeadlineKeepsSessionWorking(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	release := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		<-release
		return false
	}
	s := NewSession(rp.client(t))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	it := l.StartItem(nil, itemRQ("slow"))

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.Flush(ctx), context.DeadlineExceeded)

	close(release)
	it.Finish(finishRQ(Statuses.Passed))
	require.NoError(t, s.Flush(t.Context()))
	require.NoError(t, it.Wait(t.Context()))
	_, finishes, _ := rp.requests()
	assert.Equal(t, 1, finishes)
	require.NoError(t, s.Close(t.Context()))
}

func TestSession_CloseDeadlineStopsEverything(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	hang := func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		<-r.Context().Done() // until the client gives up
		return true
	}
	rp.onStart, rp.onLog = hang, hang
	s := NewSession(rp.client(t), WithLogBatching(LogBatcherOptions{MaxEntries: 1}))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	l.Log(logRQ("hangs"))
	it := l.StartItem(nil, itemRQ("hangs"))
	l.StartItem(it, itemRQ("queued"))
	l.StartItem(nil, itemRQ("queued too"))

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = s.Close(ctx)
	assert.Less(t, time.Since(start), 5*time.Second)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "3 reporting operations and 1 logs were not sent")
	requireStopped(t, s)

	require.NoError(t, s.Close(t.Context()), "Close is idempotent")
	l.Log(logRQ("after close"))
	require.ErrorIs(t, l.StartItem(nil, itemRQ("after close")).Wait(t.Context()), ErrSessionClosed)
	require.ErrorIs(t, s.Flush(t.Context()), ErrSessionClosed)
}

func TestSession_FinishDeadlineDoesNotFinishLaunch(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onFinish = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		<-r.Context().Done()
		return true
	}
	s := NewSession(rp.client(t))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	it := l.StartItem(nil, itemRQ("item"))
	it.Finish(finishRQ(Statuses.Passed))

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = l.Finish(ctx, finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrLaunchNotFinished)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, rp.launchFinished())

	// the finish under way was canceled, so the item may still be open: Abort finishes it
	rp.set(func() { rp.onFinish = nil })
	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1)
	assert.Equal(t, "INTERRUPTED", finishes[0].Status)
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "INTERRUPTED", rp.launchFinished()[0]["status"])
}

func TestSession_AbortDropsQueuedAndCancelsRequestUnderWay(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "hangs" {
			close(arrived)
			<-r.Context().Done()
			return true
		}
		return false
	}
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))
	suite.Log(logRQ("kept"))
	require.NoError(t, suite.Wait(t.Context()))
	it := l.StartItem(suite, itemRQ("hangs"))
	queued := l.StartItem(it, itemRQ("queued"))
	queued.Finish(finishRQ(Statuses.Passed))
	<-arrived

	start := time.Now()
	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	assert.Less(t, time.Since(start), 5*time.Second)
	requireStopped(t, s)

	require.ErrorIs(t, queued.Wait(t.Context()), ErrSessionClosed)
	assert.Empty(t, handled.all(), "what Abort drops is not an error")
	// the canceled start may have been stored: it is finished, innermost first
	finishes := rp.finishedItems()
	require.Len(t, finishes, 2)
	assert.Equal(t, it.UUID(), finishes[0].UUID)
	assert.Equal(t, suite.UUID(), finishes[1].UUID)
	require.Len(t, rp.savedLogs(), 1, "the logs the batcher holds are sent")
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "INTERRUPTED", rp.launchFinished()[0]["status"])
	for _, st := range rp.startedItems() {
		assert.NotEqual(t, "queued", st.Name)
	}
}

func TestSession_AbortReopensContainers(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))
	first := l.StartItem(suite, itemRQ("first"))
	first.Finish(finishRQ(Statuses.Passed))
	suite.Finish(finishRQ(Statuses.Passed))
	// the container gets another child after it was finished: it runs again
	second := l.StartItem(suite, itemRQ("second"))
	other := l.StartItem(nil, itemRQ("other"))
	other.Finish(finishRQ(Statuses.Passed))
	require.NoError(t, s.Flush(t.Context()))

	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	finishes := rp.finishedItems()
	require.Len(t, finishes, 5)
	assert.Equal(t, second.UUID(), finishes[3].UUID)
	assert.Equal(t, suite.UUID(), finishes[4].UUID)
	assert.Equal(t, "INTERRUPTED", finishes[4].Status)
}

func TestSession_AbortItemsLeavesTheLaunchToItsOwner(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	var suiteFinishes atomic.Int32
	c := rp.client(t)
	s := NewSession(c, sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))
	done := l.StartItem(suite, itemRQ("done"))
	done.Finish(finishRQ(Statuses.Passed))
	running := l.StartItem(suite, itemRQ("running"))
	require.NoError(t, s.Flush(t.Context()))
	rp.set(func() {
		rp.onFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
			if r.PathValue("id") == suite.UUID() && suiteFinishes.Add(1) == 1 {
				return failWith(http.StatusServiceUnavailable)(w, r, body)
			}
			return false
		}
	})

	// the suite gets a 503: AbortItems stops there, and never finishes the launch
	err = l.AbortItems(t.Context(), Statuses.Stopped, time.Now())
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusServiceUnavailable, httpErr.StatusCode)
	assert.NotErrorIs(t, err, ErrLaunchNotFinished, "the launch is not the business of AbortItems")
	requireStopped(t, s)
	assert.Empty(t, rp.launchFinished())
	finishes := rp.finishedItems()
	require.Len(t, finishes, 2, "done (PASSED), then running; the suite failed")
	assert.Equal(t, running.UUID(), finishes[1].UUID)
	assert.Equal(t, "STOPPED", finishes[1].Status)

	// the suite stayed open: the next call finishes it, still not the launch
	require.NoError(t, l.AbortItems(t.Context(), Statuses.Stopped, time.Now()))
	finishes = rp.finishedItems()
	require.Len(t, finishes, 3)
	assert.Equal(t, suite.UUID(), finishes[2].UUID)
	assert.Empty(t, rp.launchFinished())

	// the owner finishes the launch itself
	_, err = c.FinishLaunch(t.Context(), l.UUID(), finishLaunchRQ(Statuses.Stopped))
	require.NoError(t, err)
	require.Len(t, rp.launchFinished(), 1)
}

func TestLaunch_FinishAfterAbortItemsSendsNothing(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	open := l.StartItem(nil, itemRQ("open"))
	require.NoError(t, s.Flush(t.Context()))
	require.NoError(t, l.AbortItems(t.Context(), Statuses.Stopped, time.Now()))

	// AbortItems leaves the launch to its owner, and that is not Finish
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrSessionClosed)
	require.NotErrorIs(t, err, ErrLaunchNotFinished)
	assert.Empty(t, rp.launchFinished(), "Finish sends nothing after AbortItems")

	// Abort is the way out when the finish of the owner failed: it finishes the launch
	require.NoError(t, l.Abort(t.Context(), Statuses.Stopped, time.Now()))
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "STOPPED", rp.launchFinished()[0]["status"])
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1, "the item was finished once, by AbortItems")
	assert.Equal(t, open.UUID(), finishes[0].UUID)
}

func TestLaunch_AbortItemsStopsAFinishWaitingForTheQueue(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "hangs" {
			close(arrived)
			<-r.Context().Done()
			return true
		}
		return false
	}
	c := rp.client(t)
	s := NewSession(c, sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	it := l.StartItem(nil, itemRQ("hangs"))
	l.StartItem(it, itemRQ("queued")).Finish(finishRQ(Statuses.Passed))
	<-arrived

	finished := make(chan error, 1)
	go func() {
		_, err := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
		finished <- err
	}()
	time.Sleep(50 * time.Millisecond) // Finish waits for the queue to drain
	require.NoError(t, l.AbortItems(t.Context(), Statuses.Stopped, time.Now()))
	select {
	case err := <-finished:
		require.ErrorIs(t, err, ErrSessionClosed, "the owner finishes the launch, not Finish")
		require.NotErrorIs(t, err, ErrLaunchNotFinished)
	case <-time.After(5 * time.Second):
		t.Fatal("Finish still waits after AbortItems ended")
	}
	requireStopped(t, s)
	assert.Empty(t, rp.launchFinished())
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1, "the start under way may be stored: the item is finished")
	assert.Equal(t, it.UUID(), finishes[0].UUID)
	assert.Equal(t, "STOPPED", finishes[0].Status)

	_, err = c.FinishLaunch(t.Context(), l.UUID(), finishLaunchRQ(Statuses.Stopped))
	require.NoError(t, err)
	require.Len(t, rp.launchFinished(), 1)
}

func TestLaunch_AbortItemsDuringFinishWaitsForIt(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	rp.onLaunchFinish = func(_ http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) })
		<-release
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	open := l.StartItem(nil, itemRQ("open"))

	finished := make(chan error, 1)
	go func() {
		_, err := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
		finished <- err
	}()
	<-arrived
	aborted := make(chan error, 1)
	go func() { aborted <- l.AbortItems(context.Background(), Statuses.Stopped, time.Now()) }()
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, rp.finishedItems(), "AbortItems waits for the launch finish under way")

	close(release)
	require.NoError(t, <-finished)
	require.NoError(t, <-aborted)
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "PASSED", rp.launchFinished()[0]["status"])
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1)
	assert.Equal(t, open.UUID(), finishes[0].UUID)
}

func TestSession_AttachedLaunchIsNeverFinished(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.set(func() { rp.known["foreign-suite"] = true })
	s := NewSession(rp.client(t))
	l, err := s.AttachLaunch("other-launch")
	require.NoError(t, err)
	_, err = s.AttachLaunch("another")
	require.Error(t, err, "one launch per session")

	suite := l.Item("foreign-suite")
	require.NoError(t, suite.Wait(t.Context()))
	test := l.StartItem(suite, itemRQ("test"))
	test.Log(logRQ("in test"))
	suite.Log(logRQ("in suite"))
	open := l.StartItem(suite, itemRQ("open"))
	require.NoError(t, s.Flush(t.Context()))

	require.NoError(t, s.Close(t.Context()))
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrLaunchAttached)
	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))

	assert.Empty(t, rp.launchFinished(), "an attached launch is finished by its owner")
	finishes := rp.finishedItems()
	require.Len(t, finishes, 2, "only the items of the session, never the foreign one")
	assert.ElementsMatch(
		t,
		[]string{test.UUID(), open.UUID()},
		[]string{finishes[0].UUID, finishes[1].UUID},
	)
	for _, st := range rp.startedItems() {
		assert.Equal(t, "other-launch", st.Body["launchUuid"])
		assert.Equal(t, "foreign-suite", st.Parent)
	}
	for _, lg := range rp.savedLogs() {
		assert.Equal(t, "other-launch", lg["launchUuid"])
	}
}

func TestSession_Truncation(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("n", 3000)
	attrs := make([]openapi.ItemAttributesRQ, 300)
	for i := range attrs {
		attrs[i] = openapi.ItemAttributesRQ{
			Key:   openapi.PtrString(strings.Repeat("k", 200)),
			Value: "v",
		}
	}
	newRQs := func() (*openapi.StartLaunchRQ, *openapi.StartTestItemRQ, *openapi.FinishTestItemRQ) {
		launch := &openapi.StartLaunchRQ{
			Name:        long,
			Description: openapi.PtrString(long),
			Attributes:  attrs,
		}
		item := &openapi.StartTestItemRQ{
			Name: long, Description: openapi.PtrString(long), Attributes: attrs,
			UniqueId: openapi.PtrString(long), TestCaseId: openapi.PtrString(long),
		}
		finish := &openapi.FinishTestItemRQ{Description: openapi.PtrString(long), Attributes: attrs}
		return launch, item, finish
	}

	t.Run("default", func(t *testing.T) {
		t.Parallel()
		rp := newFakeRP(t)
		s := NewSession(rp.client(t))
		launch, item, finish := newRQs()
		l, err := s.StartLaunch(t.Context(), launch)
		require.NoError(t, err)
		it := l.StartItem(nil, item)
		it.Finish(finish)
		_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
		require.NoError(t, err)

		// the requests of the caller are not modified
		assert.Equal(t, long, launch.Name)
		assert.Empty(t, launch.Uuid)
		assert.Equal(t, long, item.Name)
		assert.Equal(t, long, *item.UniqueId)
		assert.Empty(t, item.Uuid)
		assert.Len(t, item.Attributes, 300)
		assert.Equal(t, long, *finish.Description)

		sentLaunch := rp.launchStarted()[0]
		assert.Len(t, sentLaunch["name"], MaxLaunchNameLength)
		assert.Len(t, sentLaunch["description"], MaxDescriptionLength)
		assert.Len(t, sentLaunch["attributes"], MaxAttributes)
		sent := rp.startedItems()[0].Body
		assert.Len(t, sent["name"], MaxItemNameLength)
		assert.True(t, strings.HasSuffix(sent["name"].(string), "..."))
		assert.Len(t, sent["uniqueId"], MaxUniqueIDLength)
		assert.Equal(t, BoundedID(long, MaxUniqueIDLength), sent["uniqueId"])
		assert.Equal(t, long, sent["testCaseId"], "the testCaseId is left to the server")
		assert.Len(t, sent["description"], MaxDescriptionLength)
		assert.Len(t, sent["attributes"], MaxAttributes)
		key := sent["attributes"].([]any)[0].(map[string]any)["key"]
		assert.Len(t, key, MaxAttributeLength)
		finished := rp.finishedItems()[0].Body
		assert.Len(t, finished["description"], MaxDescriptionLength)
		assert.Len(t, finished["attributes"], MaxAttributes)
	})

	t.Run("without truncation", func(t *testing.T) {
		t.Parallel()
		rp := newFakeRP(t)
		s := NewSession(rp.client(t), WithoutTruncation())
		launch, item, finish := newRQs()
		l, err := s.StartLaunch(t.Context(), launch)
		require.NoError(t, err)
		it := l.StartItem(nil, item)
		it.Finish(finish)
		require.NoError(t, s.Close(t.Context()))

		assert.Equal(t, long, rp.launchStarted()[0]["name"])
		sent := rp.startedItems()[0].Body
		assert.Equal(t, long, sent["name"])
		assert.Equal(t, long, sent["uniqueId"])
		assert.Len(t, sent["attributes"], 300)
		assert.Equal(t, long, rp.finishedItems()[0].Body["description"])
	})
}

func TestSession_RerunUsesUUIDOfResponse(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t))
	l, err := s.StartLaunch(
		t.Context(),
		&openapi.StartLaunchRQ{Name: "launch", Rerun: openapi.PtrBool(true)},
	)
	require.NoError(t, err)
	assert.Equal(t, "rerun-launch-uuid", l.UUID())
	assert.Empty(t, rp.launchStarted()[0]["uuid"], "the server chooses the UUID of a rerun")

	it := l.StartItem(nil, itemRQ("item"))
	it.Finish(finishRQ(Statuses.Passed))
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)
	assert.Equal(t, "rerun-launch-uuid", rp.startedItems()[0].Body["launchUuid"])
	assert.Equal(t, "rerun-launch-uuid", rp.launchFinished()[0]["_launch"])
}

func TestSession_StartLaunchFails(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onLaunchStart = failWith(http.StatusForbidden)
	s := NewSession(rp.client(t))
	_, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.ErrorIs(t, err, ErrForbidden)
	require.NoError(t, s.Close(t.Context()), "a session without a launch has nothing to close")
}

func TestSession_KeepsALimitedNumberOfErrors(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onStart = failWith(http.StatusBadRequest)
	s := NewSession(rp.client(t))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	for i := range sessionKeptErrors + 10 {
		l.StartItem(nil, itemRQ(fmt.Sprintf("item-%d", i)))
	}
	err = s.Flush(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "and 10 more reporting errors")
	require.NoError(t, s.Flush(t.Context()), "errors are returned once")
	require.NoError(t, s.Close(t.Context()))
}

func TestClassifyResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want breakerEffect
	}{
		{"success", ctx, nil, breakerReset},
		{"400", ctx, &HTTPError{StatusCode: 400}, breakerReset},
		{"429", ctx, &HTTPError{StatusCode: 429}, breakerReset},
		{"html page", ctx, &HTTPError{StatusCode: 200, notAPI: true}, breakerReset},
		{"rejected logs", ctx, fmt.Errorf("x: %w", &LogBatchError{Total: 1}), breakerReset},
		{"500", ctx, fmt.Errorf("x: %w", &HTTPError{StatusCode: 500}), breakerFailure},
		{"501", ctx, &HTTPError{StatusCode: 501}, breakerFailure},
		{"refused", ctx, &urlError, breakerFailure},
		{"canceled by the session", canceled, &urlError, breakerIgnore},
		{"not a transport error", ctx, errors.New("unable to read multipart"), breakerIgnore},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, classifyResult(tt.ctx, tt.err))
		})
	}
}

func TestBreaker_ResultOfARequestStartedBeforeTheLastFailureDoesNotCount(t *testing.T) {
	t.Parallel()
	b := breaker{threshold: 2}
	before := b.generation()
	assert.False(t, b.record(before, breakerFailure))
	// sent at the same time as the first one: the same outage
	assert.False(t, b.record(before, breakerFailure))
	assert.False(t, b.record(before, breakerReset))
	assert.True(t, b.record(b.generation(), breakerFailure))
	assert.False(t, b.record(b.generation(), breakerFailure), "it opens once")

	disabled := breaker{threshold: 0}
	for range 10 {
		assert.False(t, disabled.record(disabled.generation(), breakerFailure))
	}
}

func TestSession_FullQueueBlocksCallersUntilClosed(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	var once sync.Once
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) })
		<-r.Context().Done() // the first start hangs until the session gives up
		return true
	}
	s := NewSession(rp.client(t))
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	first := l.StartItem(nil, itemRQ("first"))
	<-arrived

	// the worker hangs in the first start: the queue fills up and the caller blocks
	var queued atomic.Int32
	done := make(chan *Item)
	go func() {
		var last *Item
		for i := range sessionQueueLimit + 10 {
			last = l.StartItem(first, itemRQ(fmt.Sprintf("item-%d", i)))
			queued.Add(1)
		}
		done <- last
	}()
	require.Eventually(
		t,
		func() bool { return queued.Load() == sessionQueueLimit },
		10*time.Second,
		time.Millisecond,
	)
	select {
	case <-done:
		t.Fatal("StartItem did not block on a full queue")
	case <-time.After(100 * time.Millisecond):
	}
	assert.EqualValues(t, sessionQueueLimit, queued.Load())

	// a full queue doesn't keep Flush past its deadline
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.Flush(ctx), context.DeadlineExceeded)

	// an expired Close drops the queue and releases the caller
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer closeCancel()
	err = s.Close(closeCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case last := <-done:
		require.ErrorIs(t, last.Wait(t.Context()), ErrSessionClosed)
	case <-time.After(10 * time.Second):
		t.Fatal("the caller is still blocked after Close")
	}
	requireStopped(t, s)
}

// clientWithTimeout is a client of the fake whose requests give up after d.
func (f *fakeRP) clientWithTimeout(t *testing.T, d time.Duration) *ReportingClient {
	t.Helper()
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Timeout: d})
	return NewReportingClient(f.URL, "prj", WithApiKeyAuth(ctx, "key"))
}

func TestSession_AbortDoesNotWaitForLogsThatHang(t *testing.T) {
	t.Parallel()
	for name, batching := range map[string]LogBatcherOptions{
		// the worker waits for a slot of the batcher
		"worker": {MaxEntries: 1, MaxInFlight: 4, FlushInterval: -1},
		// the flush timer waits for a slot, and Close for the timer
		"timer": {MaxEntries: 100, MaxInFlight: 1, FlushInterval: time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rp := newFakeRP(t)
			var logRequests atomic.Int32
			rp.onLog = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
				logRequests.Add(1)
				<-r.Context().Done()
				return true
			}
			// far longer than the test may take: only Abort ends the log requests
			s := NewSession(rp.clientWithTimeout(t, time.Minute), WithLogBatching(batching))
			s.abortLogWait = 200 * time.Millisecond
			l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
			require.NoError(t, err)
			suite := l.StartItem(nil, itemRQ("suite"))
			require.NoError(t, suite.Wait(t.Context()))
			for i := range batching.MaxInFlight {
				suite.Log(logRQ(fmt.Sprintf("under-way-%d", i)))
			}
			require.Eventually(
				t,
				func() bool { return logRequests.Load() == int32(batching.MaxInFlight) },
				5*time.Second,
				time.Millisecond,
				"all slots are taken",
			)
			for i := range 20 {
				suite.Log(logRQ(fmt.Sprintf("held-%d", i)))
			}
			time.Sleep(50 * time.Millisecond) // the worker or the timer waits for a slot now

			start := time.Now()
			err = l.Abort(context.Background(), Statuses.Interrupted, time.Now())
			assert.Less(
				t,
				time.Since(start),
				2*time.Second,
				"Abort waits for the logs only briefly",
			)
			require.ErrorIs(t, err, ErrSessionClosed, "the logs that were not sent are counted")
			require.NotErrorIs(t, err, ErrLaunchNotFinished)
			assert.Contains(t, err.Error(), "logs were not sent")
			requireStopped(t, s)

			assert.EqualValues(
				t,
				batching.MaxInFlight,
				logRequests.Load(),
				"no log is sent once Abort runs",
			)
			finishes := rp.finishedItems()
			require.Len(t, finishes, 1)
			assert.Equal(t, "INTERRUPTED", finishes[0].Status)
			require.Len(t, rp.launchFinished(), 1)
			assert.Equal(t, "INTERRUPTED", rp.launchFinished()[0]["status"])
		})
	}
}

func TestLaunch_FinishTwiceSendsOneFinish(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)

	rs, err := l.Finish(t.Context(), finishLaunchRQ(Statuses.Failed))
	require.ErrorIs(t, err, ErrSessionClosed)
	require.NotErrorIs(
		t,
		err,
		ErrLaunchNotFinished,
		"the launch is finished: nothing for Abort to do",
	)
	assert.Nil(t, rs)
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "PASSED", rp.launchFinished()[0]["status"])

	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	assert.Len(t, rp.launchFinished(), 1, "Abort doesn't finish a finished launch")
}

func TestLaunch_FinishAfterAbortSendsNothing(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	var launchFinishes atomic.Int32
	rp.onLaunchFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if launchFinishes.Add(1) == 1 {
			return failWith(http.StatusServiceUnavailable)(w, r, body)
		}
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	l.StartItem(nil, itemRQ("suite"))
	require.ErrorIs(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()), ErrLaunchNotFinished)

	// even with the launch left open by Abort: finishing it is up to Abort
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrSessionClosed)
	assert.EqualValues(t, 1, launchFinishes.Load(), "Finish sends nothing after Abort")

	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	require.Len(t, rp.launchFinished(), 2)
	assert.Equal(t, "INTERRUPTED", rp.launchFinished()[1]["status"])
}

func TestLaunch_FinishWaitingForTheQueueIsStoppedByAbort(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "hangs" {
			close(arrived)
			<-r.Context().Done()
			return true
		}
		return false
	}
	release := make(chan struct{})
	rp.onFinish = func(_ http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		<-release // the item finishes of Abort take a while
		return false
	}
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	it := l.StartItem(nil, itemRQ("hangs"))
	for i := range 10 {
		l.StartItem(it, itemRQ(fmt.Sprintf("queued-%d", i))).Finish(finishRQ(Statuses.Passed))
	}
	<-arrived

	finished := make(chan error, 1)
	go func() {
		_, err := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
		finished <- err
	}()
	time.Sleep(50 * time.Millisecond) // Finish waits for the queue to drain
	aborted := make(chan error, 1)
	go func() { aborted <- l.Abort(context.Background(), Statuses.Interrupted, time.Now()) }()

	// Abort drops the queue, which ends the wait of Finish; Finish then waits for Abort to end
	require.Eventually(t, func() bool { return len(rp.finishedItems()) == 0 && s.aborting() },
		5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, rp.launchFinished(), "no launch finish while Abort finishes the items")
	close(release)
	require.NoError(t, <-aborted)
	select {
	case err := <-finished:
		require.ErrorIs(t, err, ErrSessionClosed, "Abort finishes the launch, not Finish")
	case <-time.After(5 * time.Second):
		t.Fatal("Finish still waits after Abort ended")
	}
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "INTERRUPTED", rp.launchFinished()[0]["status"])
	assert.Empty(t, handled.all())
}

func TestLaunch_AbortDuringFinishWaitsForIt(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	rp.onLaunchFinish = func(_ http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) }) // a second launch finish fails the assertions below
		<-release
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	// an item that is never finished: Abort finishes it after the launch finish of Finish
	open := l.StartItem(nil, itemRQ("open"))

	finished := make(chan error, 1)
	go func() {
		_, err := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
		finished <- err
	}()
	<-arrived
	aborted := make(chan error, 1)
	go func() { aborted <- l.Abort(context.Background(), Statuses.Interrupted, time.Now()) }()
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, rp.finishedItems(), "Abort waits for the launch finish under way")

	close(release)
	require.NoError(t, <-finished)
	require.NoError(t, <-aborted)
	require.Len(t, rp.launchFinished(), 1, "Abort doesn't finish the launch again")
	assert.Equal(t, "PASSED", rp.launchFinished()[0]["status"])
	finishes := rp.finishedItems()
	require.Len(t, finishes, 1)
	assert.Equal(t, open.UUID(), finishes[0].UUID)
}

func TestSession_RequestThatTripsTheBreakerIsReported(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onStart = failWith(http.StatusServiceUnavailable)
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	var items []*Item
	for i := range 3 {
		items = append(items, l.StartItem(nil, itemRQ(fmt.Sprintf("root-%d", i))))
	}
	<-s.workerDone

	for _, it := range items {
		err := it.Wait(t.Context())
		var httpErr *HTTPError
		require.ErrorAs(t, err, &httpErr, "every start was sent and answered")
		var reported bool
		for _, e := range handled.all() {
			if !errors.Is(e, ErrBreakerOpen) && strings.Contains(e.Error(), it.UUID()) {
				reported = true
			}
		}
		assert.True(t, reported, "the error of %s is reported on its own", it.UUID())
	}
	err = s.Close(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)
	assert.NotContains(t, err.Error(), "not sent", "all three were sent")
}

func TestSession_LogBatchThatTripsTheBreaker(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "hangs" {
			close(arrived)
			<-r.Context().Done()
			return true
		}
		return false
	}
	gate := make(chan struct{})
	rp.onLog = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		<-gate
		return failWith(http.StatusServiceUnavailable)(w, r, body)
	}
	var handled errorRecorder
	s := NewSession(rp.client(t), WithErrorHandler(handled.handle), WithBreakerThreshold(1),
		WithLogBatching(LogBatcherOptions{MaxEntries: 1, FlushInterval: -1}))
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))
	suite.Log(logRQ("trips"))
	it := l.StartItem(suite, itemRQ("hangs"))
	<-arrived
	close(gate)

	require.ErrorIs(
		t,
		it.Wait(t.Context()),
		ErrBreakerOpen,
		"the start under way is canceled by the breaker",
	)
	<-s.workerDone
	var logErrs int
	for _, e := range handled.all() {
		var httpErr *HTTPError
		if !errors.Is(e, ErrBreakerOpen) && errors.As(e, &httpErr) {
			logErrs++
		}
	}
	assert.Equal(t, 1, logErrs, "the batch that tripped the breaker is reported on its own")
	err = s.Close(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)
	assert.Contains(t, err.Error(), "1 reporting operations and 0 logs were not sent")
}

func TestSession_CloseAgainWithEndedContext(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	_, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	require.NoError(t, s.Close(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 200 {
		require.NoError(t, s.Close(ctx), "the session has stopped already")
	}
}

func TestSession_AbortReleasesCallersOfAFullQueue(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	var once sync.Once
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) })
		<-r.Context().Done()
		return true
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	first := l.StartItem(nil, itemRQ("first"))
	<-arrived
	var queued atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range sessionQueueLimit + 10 {
			first.Log(logRQ(fmt.Sprintf("log-%d", i)))
			queued.Add(1)
		}
	}()
	require.Eventually(
		t,
		func() bool { return queued.Load() == sessionQueueLimit },
		10*time.Second,
		time.Millisecond,
	)

	// the logs queued after Abort are reported as ErrSessionClosed
	require.NotErrorIs(
		t,
		l.Abort(t.Context(), Statuses.Interrupted, time.Now()),
		ErrLaunchNotFinished,
	)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the caller is still blocked after Abort")
	}
	requireStopped(t, s)
}

func TestSession_CloseWhileTheLaunchStarts(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	rp.onLaunchStart = func(_ http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		close(arrived)
		<-release
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	started := make(chan error, 1)
	go func() {
		_, err := s.StartLaunch(context.Background(), launchRQ("launch"))
		started <- err
	}()
	<-arrived
	require.NoError(t, s.Close(t.Context()))
	close(release)

	err := <-started
	require.ErrorIs(t, err, ErrSessionClosed)
	require.ErrorIs(t, err, ErrLaunchNotFinished, "the server has the launch")
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Nil(t, s.launch)
	assert.Nil(t, s.batcher, "no goroutine of the session was started")
}

func TestSession_AbortFinishesTheParentsOfAStartThatMayBeStored(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rp.onStart = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "child" {
			return failWith(http.StatusBadGateway)(w, r, body)
		}
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	suite := l.StartItem(nil, itemRQ("suite"))
	suite.Finish(finishRQ(Statuses.Passed))
	// a new child of the finished suite gets a 5xx: it may be stored, the suite then runs again
	child := l.StartItem(suite, itemRQ("child"))
	_ = s.Flush(t.Context())

	require.NoError(t, l.Abort(t.Context(), Statuses.Interrupted, time.Now()))
	finishes := rp.finishedItems()
	require.Len(t, finishes, 3)
	assert.Equal(t, suite.UUID(), finishes[0].UUID)
	assert.Equal(t, child.UUID(), finishes[1].UUID, "the child first")
	assert.Equal(t, suite.UUID(), finishes[2].UUID, "then the suite it may have re-opened")
	assert.Equal(t, "INTERRUPTED", finishes[2].Status)
}

// TestSession_ChaosEndsCleanly runs concurrent reporting against a server that fails, answers 4xx
// and hangs at random, and ends it in one of the ways a run ends: Abort, an expiring Close and then
// Abort, Abort, Close and Finish at the same time, an expiring Finish and then Abort. Nothing may
// hang or be left running, and the fake's order checks must hold (stress it with -count and -cpu).
func TestSession_ChaosEndsCleanly(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rnd := func(n int) int { return mathrand.IntN(n) }
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	flaky := func(w http.ResponseWriter, r *http.Request, b map[string]any) bool {
		switch rnd(20) {
		case 0, 1:
			return failWith(503)(w, r, b)
		case 2:
			return failWith(400)(w, r, b)
		case 3:
			select {
			case <-r.Context().Done():
			case <-release:
			case <-time.After(time.Duration(rnd(30)) * time.Millisecond):
			}
			return failWith(502)(w, r, b)
		}
		return false
	}
	rp.onStart, rp.onFinish, rp.onLog = flaky, flaky, flaky
	var handled errorRecorder
	s := NewSession(
		rp.client(t),
		WithErrorHandler(handled.handle),
		WithBreakerThreshold(1+rnd(4)),
		WithLogBatching(
			LogBatcherOptions{MaxEntries: 2, MaxInFlight: 2, FlushInterval: time.Millisecond},
		),
	)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			root := l.StartItem(nil, itemRQ(fmt.Sprintf("g%d", g)))
			for i := range 30 {
				it := l.StartItem(root, itemRQ(fmt.Sprintf("g%d-%d", g, i)))
				it.Log(logRQ("a"))
				l.Log(logRQ("b"))
				if rnd(5) == 0 {
					ctx, cancel := context.WithTimeout(
						context.Background(),
						time.Duration(rnd(3))*time.Millisecond,
					)
					_ = s.Flush(ctx)
					cancel()
				}
				if rnd(7) == 0 {
					ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
					_ = it.Wait(ctx)
					cancel()
				}
				it.Finish(finishRQ(Statuses.Passed))
			}
			root.Finish(finishRQ(Statuses.Passed))
		})
	}
	time.Sleep(time.Duration(rnd(15)) * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(
			context.Background(),
			time.Duration(rnd(20))*time.Millisecond,
		)
		defer cancel()
		variant := rnd(4)
		t.Logf("variant %d", variant)
		switch variant {
		case 0:
			_ = l.Abort(context.Background(), Statuses.Interrupted, time.Now())
		case 1:
			_ = s.Close(ctx)
			_ = l.Abort(context.Background(), Statuses.Interrupted, time.Now())
		case 2:
			var w2 sync.WaitGroup
			w2.Go(func() { _ = l.Abort(ctx, Statuses.Interrupted, time.Now()) })
			w2.Go(func() { _ = s.Close(ctx) })
			w2.Go(func() { _, _ = l.Finish(ctx, finishLaunchRQ(Statuses.Passed)) })
			w2.Wait()
		case 3:
			_, _ = l.Finish(ctx, finishLaunchRQ(Statuses.Passed))
			_ = l.Abort(context.Background(), Statuses.Interrupted, time.Now())
		}
	}()
	finished := make(chan struct{})
	go func() { wg.Wait(); <-done; close(finished) }()
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("hang")
	}
	requireStopped(t, s)
	assert.NotPanics(t, func() { _ = s.Close(context.Background()) })
}

package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file replace sendLaunchStartEvent and are therefore not parallel: Go runs the
// parallel tests of the package only after all the sequential ones.

// analyticsCall is one call of sendLaunchStartEvent.
type analyticsCall struct {
	agentName, agentVersion string
	// launchStarted reports whether ReportPortal had started the launch when the event was sent
	launchStarted bool
}

// stubAnalytics replaces sendLaunchStartEvent with send for the test.
func stubAnalytics(t *testing.T, send func(context.Context, string, string) error) {
	t.Helper()
	orig := sendLaunchStartEvent
	t.Cleanup(func() { sendLaunchStartEvent = orig })
	sendLaunchStartEvent = send
}

// hangingEndpoint is an event endpoint that answers only when the request is canceled.
func hangingEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	// before the server is closed: Close waits for the handlers
	t.Cleanup(func() { close(release) })
	return srv
}

// postEvent posts to endpoint with a timeout, like gorp.SendLaunchStartEvent does with its 3 s.
func postEvent(ctx context.Context, endpoint string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return err
	}
	rs, err := http.DefaultClient.Do(rq)
	if err != nil {
		return fmt.Errorf("analytics: %w", err)
	}
	_ = rs.Body.Close()
	if rs.StatusCode != http.StatusNoContent {
		return fmt.Errorf("analytics: unexpected status %s", rs.Status)
	}
	return nil
}

func test2jsonEvents(t *testing.T) string {
	t.Helper()
	return writeEvents(t, []string{
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"pass","package":"p","test":"TestA","elapsed":0.1}`,
		`{"time":"2025-01-01T00:00:02Z","action":"pass","package":"p","elapsed":0.2}`,
	})
}

// report test2json sends one event with gorp's name and version once the launch is started.
func TestReportLaunch_SendsAnalyticsEvent(t *testing.T) {
	project := "testproj"
	srv, launchStarts, launchFinishes, _, _ := reportingMockServer(t, project)
	ga := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ga.Close)

	var mu sync.Mutex
	var calls []analyticsCall
	stubAnalytics(t, func(ctx context.Context, name, version string) error {
		mu.Lock()
		calls = append(calls, analyticsCall{name, version, launchStarts.Load() == 1})
		mu.Unlock()
		return postEvent(ctx, ga.URL, time.Second)
	})

	cmd := reportCmd(test2jsonEvents(t), "launch", false)
	cmd.Version = "1.2.3 (2026-12-01)" // the root command's

	launchID, _, err := reportLaunch(context.Background(), stepCfg(srv.URL, project), cmd)
	require.NoError(t, err)
	assert.Equal(t, "launch-uuid-1", launchID)
	assert.Equal(t, int32(1), launchFinishes.Load())
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []analyticsCall{{"gorp", "1.2.3", true}}, calls)
}

// A slow, failing event endpoint neither fails nor outlives report test2json: the command waits for the
// event's own timeout at most, after the launch was finished.
func TestReportLaunch_SlowAnalyticsEndpointDoesNotFailTheCommand(t *testing.T) {
	project := "testproj"
	srv, _, launchFinishes, _, _ := reportingMockServer(t, project)
	ga := hangingEndpoint(t)

	const timeout = time.Second
	var finishedBeforeEvent, eventDone atomic.Bool
	stubAnalytics(t, func(ctx context.Context, _, _ string) error {
		defer eventDone.Store(true)
		err := postEvent(ctx, ga.URL, timeout)
		finishedBeforeEvent.Store(launchFinishes.Load() == 1)
		return err
	})

	start := time.Now()
	launchID, _, err := reportLaunch(context.Background(), stepCfg(srv.URL, project),
		reportCmd(test2jsonEvents(t), "launch", false))
	require.NoError(t, err)
	assert.Equal(t, "launch-uuid-1", launchID)
	assert.Equal(t, int32(1), launchFinishes.Load())
	assert.True(t, eventDone.Load(), "the command returned before the event ended")
	assert.True(t, finishedBeforeEvent.Load(), "the event delayed the reporting")
	assert.GreaterOrEqual(t, time.Since(start), timeout)
	assert.Less(t, time.Since(start), 10*timeout)
}

// No event for a launch that was not started, nor for an input without events.
func TestReportLaunch_NoAnalyticsEventWithoutLaunch(t *testing.T) {
	var calls atomic.Int32
	stubAnalytics(t, func(context.Context, string, string) error {
		calls.Add(1)
		return errors.New("not sent")
	})

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	_, _, err := reportLaunch(context.Background(), stepCfg(failing.URL, "testproj"),
		reportCmd(test2jsonEvents(t), "launch", false))
	require.Error(t, err)

	srv, launchStarts, _, _, _ := reportingMockServer(t, "testproj")
	_, _, err = reportLaunch(context.Background(), stepCfg(srv.URL, "testproj"),
		reportCmd(writeEvents(t, nil), "launch", false))
	require.NoError(t, err)
	assert.Equal(t, int32(0), launchStarts.Load())

	assert.Equal(t, int32(0), calls.Load())
}

// report append starts no launch, so it sends no event: the command that started the launch has sent it.
func TestReportAppend_SendsNoAnalyticsEvent(t *testing.T) {
	var calls atomic.Int32
	stubAnalytics(t, func(context.Context, string, string) error {
		calls.Add(1)
		return nil
	})

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, false)
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"), event("pass", ""))
	require.NoError(t, appendTo(t, srv, file, existingUUID))

	srv.mu.Lock()
	reported := len(srv.itemFinishes)
	srv.mu.Unlock()
	assert.Equal(t, 2, reported, "the results were reported")
	assert.Zero(t, calls.Load())
}

// A canceled run (Ctrl-C) cancels the event instead of waiting for it.
func TestReportLaunch_CancelCancelsAnalyticsEvent(t *testing.T) {
	project := "testproj"
	srv, _, _, _, _ := reportingMockServer(t, project)
	ga := hangingEndpoint(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var eventErr atomic.Value
	stubAnalytics(t, func(evCtx context.Context, _, _ string) error {
		cancel() // the user presses Ctrl-C while the event is sent
		err := postEvent(evCtx, ga.URL, time.Minute)
		eventErr.Store(err)
		return err
	})

	// the run may have ended before it saw the cancellation; either way the event is canceled
	start := time.Now()
	_, _, _ = reportLaunch(
		ctx,
		stepCfg(srv.URL, project),
		reportCmd(test2jsonEvents(t), "launch", false),
	)
	assert.Less(t, time.Since(start), 30*time.Second)
	got, ok := eventErr.Load().(error)
	require.True(t, ok, "the event was not sent")
	assert.ErrorIs(t, got, context.Canceled)
}

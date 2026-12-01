package gorp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// TestMain turns the usage analytics off for the whole package: no test may reach Google Analytics.
// The tests of the analytics inject a sender of their own, see newTestAnalytics.
func TestMain(m *testing.M) {
	_ = os.Setenv(AnalyticsDisableEnv, "1")
	os.Exit(m.Run())
}

var uuidPattern = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
)

// fakeGA is a Google Analytics Measurement Protocol endpoint.
type fakeGA struct {
	*httptest.Server

	mu       sync.Mutex
	requests []fakeGARequest
	// hang makes the endpoint answer only when the request is canceled or the test ends
	hang     bool
	release  chan struct{}
	canceled chan struct{}
}

type fakeGARequest struct {
	Query       url.Values
	ContentType string
	Body        analyticsEvent
}

func newFakeGA(t *testing.T, hang bool) *fakeGA {
	t.Helper()
	f := &fakeGA{hang: hang, release: make(chan struct{}), canceled: make(chan struct{}, 1)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body analyticsEvent
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, fakeGARequest{
			Query: r.URL.Query(), ContentType: r.Header.Get("Content-Type"), Body: body,
		})
		f.mu.Unlock()
		if f.hang {
			select {
			case <-r.Context().Done():
				f.canceled <- struct{}{}
			case <-f.release:
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(f.Close)
	// before the server is closed: Close waits for the handlers
	t.Cleanup(func() { close(f.release) })
	return f
}

func (f *fakeGA) received() []fakeGARequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeGARequest(nil), f.requests...)
}

// newTestAnalytics is a sender to endpoint that keeps its rp.properties in a temporary directory and
// ignores the environment.
func newTestAnalytics(t *testing.T, endpoint string) *analyticsSender {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".rp", "rp.properties")
	return &analyticsSender{
		endpoint:       endpoint,
		measurementID:  "G-TEST",
		apiSecret:      "test-secret",
		timeout:        5 * time.Second,
		httpClient:     &http.Client{},
		lookupEnv:      func(string) (string, bool) { return "", false },
		propertiesPath: func() (string, error) { return path, nil },
	}
}

func TestAnalytics_SendsLaunchStartEvent(t *testing.T) {
	t.Parallel()
	ga := newFakeGA(t, false)
	a := newTestAnalytics(t, ga.URL)

	require.NoError(t, a.send(t.Context(), "my-agent", "1.2.3"))

	got := ga.received()
	require.Len(t, got, 1)
	assert.Equal(
		t,
		url.Values{"measurement_id": {"G-TEST"}, "api_secret": {"test-secret"}},
		got[0].Query,
	)
	assert.Equal(t, "application/json", got[0].ContentType)
	assert.Regexp(t, uuidPattern, got[0].Body.ClientID)
	require.Len(t, got[0].Body.Events, 1)
	assert.Equal(t, "start_launch", got[0].Body.Events[0].Name)
	assert.Equal(t, map[string]string{
		"client_name":    "goRP",
		"client_version": clientVersion(debug.ReadBuildInfo()),
		"interpreter":    "Go " + strings.TrimPrefix(runtime.Version(), "go"),
		"agent_name":     "my-agent",
		"agent_version":  "1.2.3",
	}, got[0].Body.Events[0].Params)

	// the same client ID next time
	require.NoError(t, a.send(t.Context(), "", ""))
	got = ga.received()
	require.Len(t, got, 2)
	assert.Equal(t, got[0].Body.ClientID, got[1].Body.ClientID)
	assert.NotContains(t, got[1].Body.Events[0].Params, "agent_name")
	assert.NotContains(t, got[1].Body.Events[0].Params, "agent_version")
}

func TestAnalytics_DisabledSendsNothing(t *testing.T) {
	t.Parallel()
	ga := newFakeGA(t, false)

	byEnv := newTestAnalytics(t, ga.URL)
	byEnv.lookupEnv = func(key string) (string, bool) { return "", key == AnalyticsDisableEnv }
	noSecret := newTestAnalytics(t, ga.URL)
	noSecret.apiSecret = ""

	for _, a := range []*analyticsSender{byEnv, noSecret} {
		require.NoError(t, a.send(t.Context(), "gorp", "1.0.0"))
		assert.Nil(t, a.start("gorp", "1.0.0"))
		// not even the client ID is created
		path, _ := a.propertiesPath()
		assert.NoFileExists(t, path)
	}
	assert.Empty(t, ga.received())
}

func TestAnalytics_DisabledByEnvironment(t *testing.T) {
	// any value turns it off, also an empty one, like getenv != null in the Java client
	t.Setenv(AnalyticsDisableEnv, "")
	a := newTestAnalytics(t, "http://127.0.0.1:1")
	a.lookupEnv = os.LookupEnv
	assert.False(t, a.enabled())

	require.NoError(t, os.Unsetenv(AnalyticsDisableEnv))
	assert.True(t, a.enabled())
}

func TestAnalytics_FailureIsAnErrorWithoutTheSecret(t *testing.T) {
	t.Parallel()
	ga := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(ga.Close)
	a := newTestAnalytics(t, ga.URL)
	err := a.send(t.Context(), "gorp", "1.0.0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")

	// nothing listens there
	a = newTestAnalytics(t, "http://127.0.0.1:1/mp/collect")
	err = a.send(t.Context(), "gorp", "1.0.0")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "test-secret")
}

func TestAnalytics_ClientIDIsKeptInRPProperties(t *testing.T) {
	t.Parallel()
	a := newTestAnalytics(t, "")
	path, _ := a.propertiesPath()

	// created with the file and its directory
	id := a.clientID()
	assert.Regexp(t, uuidPattern, id)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "client.id="+id+"\n", string(content))
	assert.Equal(t, id, a.clientID())

	// the one of another client (Python writes "key = value"), other lines kept
	other := "# written by the Python client\nfoo = bar\nclient.id = 0a1b2c3d-0000-4000-8000-000000000001\n"
	require.NoError(t, os.WriteFile(path, []byte(other), 0o600))
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-000000000001", a.clientID())
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, other, string(content))

	// added to a file without it, which keeps its lines
	require.NoError(t, os.WriteFile(path, []byte("foo=bar\n! comment\nbaz: qux"), 0o600))
	id = a.clientID()
	assert.Regexp(t, uuidPattern, id)
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "foo=bar\n! comment\nbaz: qux\nclient.id="+id+"\n", string(content))
	assert.Equal(t, id, a.clientID())
}

func TestAnalytics_ClientIDOnIOErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// the directory ".rp" is a file: nothing can be read or stored
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".rp"), []byte("x"), 0o600))
	a := newTestAnalytics(t, "")
	a.propertiesPath = func() (string, error) { return filepath.Join(dir, ".rp", "rp.properties"), nil }

	first, second := a.clientID(), a.clientID()
	assert.Regexp(t, uuidPattern, first)
	assert.Regexp(t, uuidPattern, second)
	assert.NotEqual(t, first, second)

	a.propertiesPath = func() (string, error) { return "", os.ErrNotExist }
	assert.Regexp(t, uuidPattern, a.clientID())
}

func TestAnalytics_RPPropertiesInHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	path, err := rpPropertiesPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".rp", "rp.properties"), path)
}

func TestAnalyticsTransport(t *testing.T) {
	t.Parallel()
	base := &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 7}
	got := analyticsTransport(base)
	assert.NotSame(t, base, got)
	assert.Equal(t, 7, got.MaxIdleConns)
	assert.True(t, got.DisableKeepAlives)
	assert.False(t, base.DisableKeepAlives)

	// http.DefaultTransport replaced by a wrapper
	wrapped := roundTripperFunc(
		func(r *http.Request) (*http.Response, error) { return base.RoundTrip(r) },
	)
	got = analyticsTransport(wrapped)
	assert.NotNil(t, got.Proxy)
	assert.True(t, got.DisableKeepAlives)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadProperty(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]string{
		"":                              "",
		"client.id=a":                   "a",
		"client.id = a\n":               "a",
		"  client.id:a\r\n":             "a",
		"client.id a":                   "a",
		"client.id=":                    "",
		"# client.id=a\n!client.id=b":   "",
		"client.idx=a\nclient.i=b":      "",
		"x=1\nclient.id=a\nclient.id=b": "b",
		"client.id=a\nclient.id=":       "",
	} {
		assert.Equal(t, want, readProperty([]byte(content), "client.id"), "%q", content)
	}
}

func TestClientVersion(t *testing.T) {
	t.Parallel()
	const module = "github.com/reportportal/goRP/v5"
	assert.Equal(t, "unknown", clientVersion(nil, false))
	assert.Equal(t, "5.1.0", clientVersion(&debug.BuildInfo{
		Main: debug.Module{Path: module, Version: "v5.1.0"},
	}, true))
	assert.Equal(t, "unknown", clientVersion(&debug.BuildInfo{
		Main: debug.Module{Path: module, Version: "(devel)"},
	}, true))
	assert.Equal(t, "5.2.0", clientVersion(&debug.BuildInfo{
		Main: debug.Module{Path: "example.com/agent", Version: "v1.0.0"},
		Deps: []*debug.Module{
			{Path: "example.com/other", Version: "v9.9.9"},
			{Path: module, Version: "v5.2.0"},
		},
	}, true))
	assert.Equal(t, "5.3.0", clientVersion(&debug.BuildInfo{
		Main: debug.Module{Path: "example.com/agent"},
		Deps: []*debug.Module{
			{
				Path:    module,
				Version: "v5.2.0",
				Replace: &debug.Module{Path: "../goRP", Version: "v5.3.0"},
			},
		},
	}, true))
	assert.Equal(t, "unknown", clientVersion(&debug.BuildInfo{
		Main: debug.Module{Path: "example.com/agent"},
	}, true))
}

func TestAgentFromAttributes(t *testing.T) {
	t.Parallel()
	attrs := append([]openapi.ItemAttributesRQ{
		{Key: openapi.PtrString("agent"), Value: "user|attribute"}, // not a system one
	}, SystemAttributes("ginkgo-rp", "0.1.0")...)
	name, version := agentFromAttributes(attrs)
	assert.Equal(t, "ginkgo-rp", name)
	assert.Equal(t, "0.1.0", version)

	name, version = agentFromAttributes(
		[]openapi.ItemAttributesRQ{systemAttribute("Agent", "noversion")},
	)
	assert.Empty(t, name)
	assert.Empty(t, version)
	name, version = agentFromAttributes(nil)
	assert.Empty(t, name)
	assert.Empty(t, version)
}

// withAnalytics makes a session send its usage event with a.
func withAnalytics(a *analyticsSender) SessionOption {
	return func(o *sessionOptions) { o.analytics = a }
}

func TestSession_StartLaunchSendsAnalytics(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	ga := newFakeGA(t, false)
	s := NewSession(rp.client(t), withAnalytics(newTestAnalytics(t, ga.URL)))

	rq := launchRQ("launch")
	rq.Attributes = SystemAttributes("my-agent", "2.0.0")
	l, err := s.StartLaunch(t.Context(), rq)
	require.NoError(t, err)
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)
	requireStopped(t, s)

	// Finish waited for it
	got := ga.received()
	require.Len(t, got, 1)
	params := got[0].Body.Events[0].Params
	assert.Equal(t, "my-agent", params["agent_name"])
	assert.Equal(t, "2.0.0", params["agent_version"])
	assert.Equal(t, "goRP", params["client_name"])
}

func TestSession_NoAnalytics(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	ga := newFakeGA(t, false)

	// an attached launch was started elsewhere: its owner sent the event
	attached := NewSession(rp.client(t), withAnalytics(newTestAnalytics(t, ga.URL)))
	l, err := attached.AttachLaunch("launch-uuid")
	require.NoError(t, err)
	_, err = l.Finish(t.Context(), nil)
	require.ErrorIs(t, err, ErrLaunchAttached)

	off := NewSession(rp.client(t), withAnalytics(newTestAnalytics(t, ga.URL)), WithoutAnalytics())
	l, err = off.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)

	// by default, AGENT_NO_ANALYTICS of TestMain
	def := NewSession(rp.client(t))
	require.NotNil(t, def.opts.analytics)
	l, err = def.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	assert.Nil(t, def.analytics)
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)

	assert.Empty(t, ga.received())
}

func TestSession_HangingAnalyticsDoesNotHoldUpFinish(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	ga := newFakeGA(t, true)
	a := newTestAnalytics(t, ga.URL)
	a.timeout = 200 * time.Millisecond
	s := NewSession(rp.client(t), withAnalytics(a))

	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	started := time.Now()
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 2*time.Second)
	requireStopped(t, s)
	// the request was canceled, and its goroutine ended
	select {
	case <-ga.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the analytics request was not canceled")
	}
	select {
	case <-s.analytics.done:
	default:
		t.Fatal("the analytics goroutine is still running")
	}
}

func TestSession_CloseAndAbortDoNotWaitForAnalytics(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(context.Context, *Launch) error{
		"close with an ended ctx": func(ctx context.Context, l *Launch) error {
			ended, cancel := context.WithCancel(ctx)
			cancel()
			_ = l.s.Close(ended)
			return nil
		},
		"abort": func(ctx context.Context, l *Launch) error {
			return l.Abort(ctx, Statuses.Stopped, time.Now())
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rp := newFakeRP(t)
			ga := newFakeGA(t, true)
			a := newTestAnalytics(t, ga.URL)
			a.timeout = time.Minute
			s := NewSession(rp.client(t), withAnalytics(a))

			l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
			require.NoError(t, err)
			// the request is under way
			require.Eventually(
				t,
				func() bool { return len(ga.received()) == 1 },
				5*time.Second,
				10*time.Millisecond,
			)
			started := time.Now()
			require.NoError(t, end(t.Context(), l))
			assert.Less(t, time.Since(started), 5*time.Second)
			select {
			case <-s.analytics.done:
			default:
				t.Fatal("the analytics goroutine is still running")
			}
		})
	}
}

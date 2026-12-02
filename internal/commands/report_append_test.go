package commands

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	gorppkg "github.com/reportportal/goRP/v5/pkg/gorp"
)

const (
	existingUUID = "11111111-2222-3333-4444-555555555555"
	// the events of event() are stamped 2025-01-01T00:00:00Z
	launchBeforeEvents = `"2024-12-31T23:00:00Z"`
	launchAfterEvents  = `"2025-06-01T00:00:00Z"`
)

// appendServer is a ReportPortal fake for `report append`: it knows the launch existingUUID with the
// given status and start time, and counts the requests an appending reporter must never send.
type appendServer struct {
	*recordingServer

	lookups      atomic.Int32
	launchStarts atomic.Int32
}

func newAppendServer(
	t *testing.T,
	status, startTime string,
	failLogSaving bool,
) *appendServer {
	t.Helper()

	const project = "proj"
	as := &appendServer{recordingServer: newRecordingServer(t, project, failLogSaving)}
	reporting := as.Config.Handler
	mux := http.NewServeMux()
	mux.HandleFunc(
		"GET /api/v1/"+project+"/launch/uuid/{uuid}",
		func(w http.ResponseWriter, r *http.Request) {
			as.lookups.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if r.PathValue("uuid") != existingUUID {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `{"errorCode":4041,"message":"Launch not found"}`)
				return
			}
			_, _ = fmt.Fprintf(
				w,
				`{"id":7,"uuid":%q,"name":"shared","status":%q,"startTime":%s}`,
				existingUUID,
				status,
				startTime,
			)
		},
	)
	mux.HandleFunc("POST /api/v2/"+project+"/launch", func(w http.ResponseWriter, r *http.Request) {
		as.launchStarts.Add(1)
		reporting.ServeHTTP(w, r)
	})
	mux.Handle("/", reporting)
	as.Config.Handler = mux

	return as
}

// appendCmd is a command with the flags of `report append`.
func appendCmd(t *testing.T, file, uuid string) *cli.Command {
	t.Helper()
	flags := append([]cli.Flag{&cli.StringFlag{Name: "launch-uuid"}}, test2jsonItemFlags()...)
	cmd := &cli.Command{Flags: flags}
	require.NoError(t, cmd.Set("launch-uuid", uuid))
	require.NoError(t, cmd.Set("file", file))
	return cmd
}

func appendTo(t *testing.T, srv *appendServer, file, uuid string) error {
	t.Helper()
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, err := reportAppend(t.Context(), cfg, appendCmd(t, file, uuid))
	return err
}

func flagNames(flags []cli.Flag) []string {
	var names []string
	for _, f := range flags {
		names = append(names, f.Names()...)
	}
	return names
}

func TestReportCommands_Flags(t *testing.T) {
	t.Parallel()

	appendFlags := flagNames(reportAppendCommand.Flags)
	for _, name := range []string{"launch-uuid", "file", "f", "reportEmptyPkg", "ep", "skipped-issue", "retries"} {
		assert.Contains(t, appendFlags, name)
	}
	for _, name := range []string{
		"launchName", "attr", "description", "mode", "rerun", "rerun-of",
		"print-launch-uuid", "quality-gate-check", "quality-gate-timeout", "quality-gate-check-interval",
	} {
		assert.NotContains(t, appendFlags, name, "a launch-level flag means nothing for append")
	}
	idx := slices.IndexFunc(reportAppendCommand.Flags, func(f cli.Flag) bool {
		return slices.Contains(f.Names(), "launch-uuid")
	})
	require.GreaterOrEqual(t, idx, 0)
	launchUUID, ok := reportAppendCommand.Flags[idx].(*cli.StringFlag)
	require.True(t, ok)
	assert.True(t, launchUUID.Required)

	assert.NotContains(t, flagNames(reportTest2JsonCommand.Flags), "launch-uuid",
		"test2json always starts its own launch")
	assert.Contains(t, reportCommand.Commands, reportAppendCommand)
}

func TestReportAppend_ReportsIntoExistingLaunch(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, false)
	file := writeEventLines(
		t,
		event("run", "TestOne"),
		event("output", "TestOne"),
		event("fail", "TestOne"),
		event("fail", ""),
	)

	require.NoError(t, appendTo(t, srv, file, existingUUID))

	assert.EqualValues(t, 1, srv.lookups.Load())
	assert.Zero(t, srv.launchStarts.Load(), "the launch exists: it must not be started")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Empty(
		t,
		srv.launchFinish,
		"the launch belongs to somebody else: it must not be finished",
	)
	require.Len(t, srv.itemFinishes, 2)
	for _, finish := range srv.itemFinishes {
		assert.Contains(t, finish, `"launchUuid":"`+existingUUID+`"`)
	}
}

func TestReportAppend_FinishedLaunchIsOnlyAWarning(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, "PASSED", "1735686000000", false) // epoch milliseconds
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"), event("pass", ""))

	require.NoError(t, appendTo(t, srv, file, existingUUID))

	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Len(t, srv.itemFinishes, 2)
	assert.Empty(t, srv.launchFinish)
}

func TestReportAppend_DoesNotFinishLaunchOnInterrupt(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, true) // saving logs fails
	file := writeEvents(t, []string{
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"output","package":"p","test":"TestA","output":"x\n"}`,
	})

	require.Error(t, appendTo(t, srv, file, existingUUID))

	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Len(t, srv.itemFinishes, 2, "the items of this reporter are still finished")
	for _, finish := range srv.itemFinishes {
		assert.Contains(t, finish, `"status":"INTERRUPTED"`)
	}
	assert.Empty(t, srv.launchFinish, "an interrupted append must not finish the shared launch")
}

func TestReportAppend_RejectsEventsOlderThanLaunch(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchAfterEvents, false)
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"), event("pass", ""))

	err := appendTo(t, srv, file, existingUUID)

	require.ErrorIs(t, err, errEventsBeforeLaunch)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Empty(t, srv.itemFinishes, "nothing is reported")
	assert.Empty(t, srv.launchFinish)
}

func TestReportAppend_EmptyInputIsNotAnError(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, false)

	require.NoError(t, appendTo(t, srv, writeEvents(t, nil), existingUUID))
	assert.Zero(t, srv.launchStarts.Load())
}

func TestReportAppend_UnknownLaunchFailsAtOnce(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, false)
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"))

	err := appendTo(t, srv, file, "unknown")

	require.ErrorContains(t, err, "launch unknown not found")
	require.ErrorContains(t, err, "not created yet")
	var httpErr *gorppkg.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
	assert.EqualValues(t, 1, srv.lookups.Load(), "the launch is looked up once, not polled")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Empty(t, srv.itemFinishes, "nothing is reported")
}

func TestLookUpLaunch_OtherErrors(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	rp := buildReportingClient(
		t.Context(),
		&clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"},
	)

	_, err := lookUpLaunch(t.Context(), rp, existingUUID)

	require.ErrorContains(t, err, "looking up launch")
	assert.NotContains(t, err.Error(), "not found")
	assert.EqualValues(t, 1, calls.Load())
}

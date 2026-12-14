package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gorppkg "github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// The fixtures in testdata/panic are real `go test -json -trimpath` output of Go 1.27.4:
//   - panic.jsonl: TestPassed, then TestPanics, which logs "before" and "panic: not a real one" with t.Log,
//     then writes to a nil map;
//   - subtest.jsonl: TestParent/ok passes, TestParent/boom logs "before" and panics. test2json attributes
//     the panic to TestParent, after the subtest's "fail";
//   - timeout.jsonl: TestSlow sleeps past `-timeout 1s`; the timeout panic dumps several goroutines and
//     the test gets no "fail" event.

// logServer is a ReportPortal fake that gives every started item its own ID and records the saved logs.
type logServer struct {
	mu    sync.Mutex
	items map[string]string // item name -> ID
	logs  []openapi.SaveLogRQ
}

func newLogServer(t *testing.T, project string) (*logServer, *httptest.Server) {
	t.Helper()
	rec := &logServer{items: map[string]string{}}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/"+project+"/launch", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]string{"id": "launch-1"})
	})
	mux.HandleFunc(
		"PUT /api/v2/"+project+"/launch/launch-1/finish",
		func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]string{"id": "launch-1"})
		},
	)
	mux.HandleFunc("POST /api/v2/"+project+"/item/", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		rec.mu.Lock()
		id := fmt.Sprintf("item-%d", len(rec.items)+1)
		rec.items[body.Name] = id
		rec.mu.Unlock()
		reply(w, map[string]string{"id": id})
	})
	mux.HandleFunc(
		"PUT /api/v2/"+project+"/item/{id}",
		func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]string{"message": "finished"})
		},
	)
	mux.HandleFunc("POST /api/v2/"+project+"/log", func(w http.ResponseWriter, r *http.Request) {
		var batch []openapi.SaveLogRQ
		require.NoError(t, json.Unmarshal([]byte(r.FormValue("json_request_part")), &batch))
		rec.mu.Lock()
		rec.logs = append(rec.logs, batch...)
		rec.mu.Unlock()
		reply(w, map[string]any{"responses": []map[string]string{{"id": "log-1"}}})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return rec, srv
}

// reportFixture reports a testdata/panic stream and returns the fake server's records.
func reportFixture(t *testing.T, name string) *logServer {
	t.Helper()
	project := "testproj"
	rec, srv := newLogServer(t, project)
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}
	cmd := reportCmd(filepath.Join("testdata", "panic", name), "panic-launch", false)

	_, _, err := reportLaunch(context.Background(), cfg, cmd)
	require.NoError(t, err)
	return rec
}

// logsOf returns the logs of the item with the given name, in the order they were sent.
func (rec *logServer) logsOf(t *testing.T, item string) []openapi.SaveLogRQ {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	id, ok := rec.items[item]
	require.Truef(t, ok, "no item named %q", item)
	var out []openapi.SaveLogRQ
	for _, l := range rec.logs {
		if l.GetItemUuid() == id {
			out = append(out, l)
		}
	}
	return out
}

func errorLogs(logs []openapi.SaveLogRQ) []openapi.SaveLogRQ {
	var out []openapi.SaveLogRQ
	for _, l := range logs {
		if l.GetLevel() == gorppkg.LogLevelError {
			out = append(out, l)
		}
	}
	return out
}

func TestReportLaunch_PanicIsOneErrorLog(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "panic.jsonl")

	logs := rec.logsOf(t, "TestPanics")
	errs := errorLogs(logs)
	require.Len(t, errs, 1, "the panic and its trace are one ERROR log")
	msg := errs[0].GetMessage()
	assert.True(
		t,
		strings.HasPrefix(
			msg,
			"panic: assignment to entry in nil map [recovered, repanicked]\n\ngoroutine ",
		),
		msg,
	)
	assert.Contains(t, msg, "\nexample.com/pan.TestPanics(")
	assert.Contains(t, msg, "\texample.com/pan/pan_test.go:11 +0x")
	assert.True(t, strings.HasSuffix(msg, "\ttesting/testing.go:2260 +0x3b8\n"), msg)
	assert.NotContains(
		t,
		msg,
		"\n\n\t",
		"trace lines are kept as printed, not separated by blank lines",
	)

	// ordinary output keeps its level, including a t.Log line that mentions "panic: "
	for _, l := range logs {
		if l.GetLevel() == gorppkg.LogLevelError {
			continue
		}
		assert.Equal(t, gorppkg.LogLevelInfo, l.GetLevel())
	}
	var messages []string
	for _, l := range logs {
		messages = append(messages, l.GetMessage())
	}
	assert.Contains(t, messages, "    pan_test.go:8: before\n")
	assert.Contains(t, messages, "    pan_test.go:9: panic: not a real one\n")
	assert.Contains(t, messages, "--- FAIL: TestPanics (0.00s)\n")

	assert.Empty(t, errorLogs(rec.logsOf(t, "TestPassed")))
}

func TestReportLaunch_PanicInSubtestIsLoggedOnTheParent(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "subtest.jsonl")

	errs := errorLogs(rec.logsOf(t, "TestParent"))
	require.Len(t, errs, 1)
	msg := errs[0].GetMessage()
	assert.True(
		t,
		strings.HasPrefix(msg, "panic: showcase: unexpected error [recovered, repanicked]\n"),
		msg,
	)
	assert.Contains(t, msg, "\nexample.com/pan.TestParent.func2(")
	assert.True(
		t,
		strings.HasSuffix(
			msg,
			"created by testing.(*T).Run in goroutine 34\n\ttesting/testing.go:2260 +0x3b8\n",
		),
		msg,
	)

	assert.Empty(t, errorLogs(rec.logsOf(t, "boom")))
	assert.Empty(t, errorLogs(rec.logsOf(t, "ok")))
}

func TestReportLaunch_TimeoutPanicIsOneErrorLog(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "timeout.jsonl")

	logs := rec.logsOf(t, "TestSlow")
	errs := errorLogs(logs)
	require.Len(t, errs, 1, "all goroutine traces of the timeout are one ERROR log")
	msg := errs[0].GetMessage()
	assert.True(
		t,
		strings.HasPrefix(
			msg,
			"panic: test timed out after 1s\n\trunning tests:\n\t\tTestSlow (1s)\n",
		),
		msg,
	)
	assert.Contains(t, msg, "\ngoroutine 1 [chan receive]:\n")
	assert.Contains(t, msg, "\nexample.com/tmo.TestSlow(")
	assert.Equal(t, 2, len(logs)-len(errs), "only the RUN frame and the t.Log line stay INFO")
}

func TestReporterLog_PanicBlock(t *testing.T) {
	t.Parallel()

	t.Run("closed by output of another test", func(t *testing.T) {
		t.Parallel()
		rep := newTestReporter()
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))
		other := outputEvent("hello\n", "")
		other.Test = "TestTwo"
		rep.log(other)
		rep.log(outputEvent("plain line\n", ""))

		require.Len(t, rep.logs, 3)
		assert.Equal(t, gorppkg.LogLevelError, rep.logs[0].GetLevel())
		assert.Equal(t, "panic: boom\ngoroutine 1 [running]:\n", rep.logs[0].GetMessage())
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[1].GetLevel())
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[2].GetLevel())
	})

	t.Run("closed by a frame", func(t *testing.T) {
		t.Parallel()
		rep := newTestReporter()
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("FAIL\tpkg\t0.1s\n", testOutputTypeFrame))

		require.Len(t, rep.logs, 2)
		assert.Equal(t, "panic: boom\n", rep.logs[0].GetMessage())
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[1].GetLevel())
	})

	t.Run("never extends a log that was already sent", func(t *testing.T) {
		t.Parallel()
		rep := newTestReporter()
		rep.log(outputEvent("panic: boom\n", ""))
		rep.logs = []*openapi.SaveLogRQ{} // as after a flush
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))

		require.Len(t, rep.logs, 1)
		assert.Equal(t, "goroutine 1 [running]:\n", rep.logs[0].GetMessage())
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[0].GetLevel())
	})

	t.Run("t.Log mentioning panic stays INFO", func(t *testing.T) {
		t.Parallel()
		rep := newTestReporter()
		rep.log(outputEvent("    x_test.go:3: panic: not one\n", ""))
		rep.log(outputEvent("plain line\n", ""))

		require.Len(t, rep.logs, 2)
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[0].GetLevel())
		assert.Equal(t, gorppkg.LogLevelInfo, rep.logs[1].GetLevel())
	})
}

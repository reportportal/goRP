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
//     the test gets no "fail" event;
//   - fatal.jsonl: TestFatal writes a map from several goroutines: "fatal error: concurrent map writes";
//   - not_a_panic.jsonl: TestFake passes after printing "panic: just text" and more lines with fmt;
//   - testmain.jsonl: TestMain panics before any test runs.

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

func TestReportLaunch_FatalErrorIsOneErrorLog(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "fatal.jsonl")

	logs := rec.logsOf(t, "TestFatal")
	errs := errorLogs(logs)
	require.Len(t, errs, 1)
	msg := errs[0].GetMessage()
	assert.True(t, strings.HasPrefix(msg, "fatal error: concurrent map writes\n\ngoroutine "), msg)
	assert.True(t, strings.HasSuffix(msg, "\texample.com/fatal/x_test.go:9 +0x58\n"), msg)
	assert.Len(t, logs, 3, "the RUN frame, the t.Log line and the fatal error")
}

func TestReportLaunch_PanicTextWithoutTraceStaysInfo(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "not_a_panic.jsonl")

	logs := rec.logsOf(t, "TestFake")
	assert.Empty(t, errorLogs(logs))
	var messages []string
	for _, l := range logs {
		messages = append(messages, l.GetMessage())
	}
	assert.Equal(t, []string{
		"=== RUN   TestFake\n",
		"panic: just text\n",
		"line 2\n",
		"    x_test.go:12: tlog after\n",
		"stderr line\n",
		"--- PASS: TestFake (0.00s)\n",
	}, messages, "the held lines are sent one by one, in order")
	assert.NotEqual(t, logs[1].Time, logs[2].Time, "each held line keeps its own time")
	assert.Empty(t, errorLogs(rec.logsOf(t, "TestNext")))
}

// A panic in TestMain before any test ran has no test and no suite yet: the log goes to the launch.
func TestReportLaunch_TestMainPanicIsLoggedOnTheLaunch(t *testing.T) {
	t.Parallel()
	rec := reportFixture(t, "testmain.jsonl")

	rec.mu.Lock()
	defer rec.mu.Unlock()
	errs := errorLogs(rec.logs)
	require.Len(t, errs, 1)
	assert.True(
		t,
		strings.HasPrefix(errs[0].GetMessage(), "panic: main boom\n\ngoroutine 1 [running]:\n"),
	)
	assert.Empty(t, errs[0].GetItemUuid())
	assert.Equal(t, "launch-1", errs[0].LaunchUuid)
}

// The panic is the 10th log of the test, where a batch of 10 logs is sent: it must still hold all the trace.
func TestReportLaunch_PanicAtBatchBoundary(t *testing.T) {
	t.Parallel()
	ev := func(action, output string) string {
		return fmt.Sprintf(
			`{"Time":"2025-01-01T00:00:00Z","Action":%q,"Package":"p","Test":"TestA","Output":%q}`,
			action, output,
		)
	}
	lines := []string{ev("run", "")}
	for i := 1; i < logsBatchSize; i++ {
		lines = append(lines, ev("output", fmt.Sprintf("line %d\n", i)))
	}
	lines = append(lines,
		ev("output", "panic: boom\n"), ev("output", "\n"), ev("output", "goroutine 1 [running]:\n"),
		ev("output", "p.TestA()\n"), ev("output", "\tp/x_test.go:3 +0x1\n"), ev("fail", ""),
		`{"Time":"2025-01-01T00:00:00Z","Action":"fail","Package":"p"}`)

	project := "testproj"
	rec, srv := newLogServer(t, project)
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}
	_, _, err := reportLaunch(
		context.Background(),
		cfg,
		reportCmd(writeEvents(t, lines), "launch", false),
	)
	require.NoError(t, err)

	logs := rec.logsOf(t, "TestA")
	require.Len(t, logs, logsBatchSize)
	errs := errorLogs(logs)
	require.Len(t, errs, 1)
	assert.Equal(
		t,
		"panic: boom\n\ngoroutine 1 [running]:\np.TestA()\n\tp/x_test.go:3 +0x1\n",
		errs[0].GetMessage(),
	)
}

func TestReporterLog_PanicBlock(t *testing.T) {
	t.Parallel()

	t.Run("closed by output of another test", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))
		other := outputEvent("hello\n", "")
		other.Test = "TestTwo"
		rep.log(other)
		rep.log(outputEvent("plain line\n", ""))

		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 3)
		assert.Equal(t, gorppkg.LogLevelError, logs[0]["level"])
		assert.Equal(t, "panic: boom\ngoroutine 1 [running]:\n", logs[0]["message"])
		assert.Equal(t, gorppkg.LogLevelInfo, logs[1]["level"])
		assert.Equal(t, gorppkg.LogLevelInfo, logs[2]["level"])
	})

	t.Run("closed by a frame", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))
		rep.log(outputEvent("FAIL\tpkg\t0.1s\n", testOutputTypeFrame))

		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 2)
		assert.Equal(t, "panic: boom\ngoroutine 1 [running]:\n", logs[0]["message"])
		assert.Equal(t, gorppkg.LogLevelInfo, logs[1]["level"])
	})

	t.Run("held until closed", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))
		require.NotNil(t, rep.panic)
		require.Nil(t, rep.pendingLog)
		rep.closePanic()

		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 1)
		assert.Equal(t, gorppkg.LogLevelError, logs[0]["level"])
	})

	t.Run("without a trace the lines are logged as usual", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: just text\n", ""))
		rep.log(outputEvent("\tindented\n", ""))
		rep.closePanic()

		// exactly what the pre-existing tab merge does with the two lines
		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 1)
		assert.Equal(t, "panic: just text\n\n\tindented\n", logs[0]["message"])
	})

	t.Run("t.Log mentioning panic stays INFO", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("    x_test.go:3: panic: not one\n", ""))
		rep.log(outputEvent("plain line\n", ""))

		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 2)
		assert.Equal(t, gorppkg.LogLevelInfo, logs[0]["level"])
		assert.Equal(t, gorppkg.LogLevelInfo, logs[1]["level"])
	})

	t.Run("a huge trace is cut with a marker", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: boom\n", ""))
		rep.log(outputEvent("goroutine 1 [running]:\n", ""))
		frame := strings.Repeat("x", 1023) + "\n"
		n := maxPanicLogSize/len(frame) + 10
		for range n {
			rep.log(outputEvent(frame, ""))
		}
		rep.closePanic()

		logs := sentLogs(t, rep, rec)
		require.Len(t, logs, 1)
		msg, _ := logs[0]["message"].(string)
		assert.LessOrEqual(t, len(msg), maxPanicLogSize+100)
		assert.True(t, strings.HasPrefix(msg, "panic: boom\ngoroutine 1 [running]:\n"))
		assert.Regexp(t, `\n\.\.\. \[\d+ bytes of the output omitted\]\n$`, msg)
	})

	t.Run("a long text without a trace is released as INFO", func(t *testing.T) {
		t.Parallel()
		rep, rec := newTestReporter(t)
		rep.log(outputEvent("panic: just text\n", ""))
		line := strings.Repeat("y", 1023) + "\n"
		for range maxPanicLogSize/len(line) + 1 {
			rep.log(outputEvent(line, ""))
		}
		assert.Nil(t, rep.panic, "the block is closed once it is too big to be a crash header")
		logs := sentLogs(t, rep, rec)
		assert.NotEmpty(t, logs)
		for _, l := range logs {
			assert.NotEqual(t, gorppkg.LogLevelError, l["level"])
		}
	})
}

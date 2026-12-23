package commands

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// The fixtures in testdata/interrupted are real `go test -json` streams of Go 1.27.4 (goroutine dumps
// trimmed): conformance/showcase_test.go run with -timeout=1s (timeout.jsonl), stopped with SIGINT
// (signal.jsonl) or SIGTERM (sigterm.jsonl); the SIGINT stream cut after the last event of the running
// test (eof.jsonl: the producer of the stream died); a test that fails an assertion and then hangs until
// the timeout; parallel subtests cut off by the timeout while paused; and a panic in a goroutine (no
// timeout, no signal). Reviewer probes: a test that prints "signal: interrupt" itself (spoof.jsonl), the
// signal line glued to test output (sig-partial.jsonl), SIGINT in TestMain after the tests
// (sig-main.jsonl), a timeout after failed subtests (sub.jsonl), and go test ./... with interleaved
// packages (sig-multi.jsonl, multi.jsonl).

// itemFinish is one finish-item request the recording server received.
type itemFinish struct {
	item, status string
}

func (rs *recordingServer) finishes(t *testing.T) []itemFinish {
	t.Helper()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := make([]itemFinish, 0, len(rs.itemFinishes))
	for _, f := range rs.itemFinishes {
		path, body, _ := strings.Cut(f, " ")
		status := ""
		for _, s := range []string{"PASSED", "FAILED", "SKIPPED", "INTERRUPTED"} {
			if strings.Contains(body, `"status":"`+s+`"`) {
				status = s
			}
		}
		assert.NotContains(t, body, `"issue"`, "no issue is sent for %s", path)
		out = append(out, itemFinish{item: path[strings.LastIndex(path, "/")+1:], status: status})
	}
	return out
}

func reportFixture(t *testing.T, name string) (*recordingServer, string, error) {
	t.Helper()
	srv := newRecordingServer(t, "testproj", false)
	cfg := &clientConfig{URL: srv.URL, Project: "testproj", ApiKey: "tok"}
	launchID, _, err := reportLaunch(t.Context(), cfg,
		reportCmd(filepath.Join("testdata", "interrupted", name), "launch", false))
	return srv, launchID, err
}

func TestReportLaunch_CutOffTests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		fixture         string
		wantFinishes    []itemFinish
		wantInterrupted bool
		wantLaunch      string
	}{
		{
			// -timeout: the running test has only "run", then the panic line and the package "fail"
			fixture:      "timeout.jsonl",
			wantFinishes: []itemFinish{{"test-1", "INTERRUPTED"}, {"suite-1", "FAILED"}},
			wantLaunch:   "FAILED",
		},
		{
			// an assertion failed before the timeout: the test stays FAILED
			fixture:      "timeout-after-error.jsonl",
			wantFinishes: []itemFinish{{"test-1", "FAILED"}, {"suite-1", "FAILED"}},
			wantLaunch:   "FAILED",
		},
		{
			// the running subtest, the paused ones and their parent, innermost first
			fixture: "timeout-parallel.jsonl",
			wantFinishes: []itemFinish{
				{"test-4", "INTERRUPTED"},
				{"test-3", "INTERRUPTED"},
				{"test-2", "INTERRUPTED"},
				{"test-1", "INTERRUPTED"},
				{"suite-1", "FAILED"},
			},
			wantLaunch: "FAILED",
		},
		{
			// SIGINT to the test binary: "signal: interrupt", then the package "fail"
			fixture: "signal.jsonl",
			wantFinishes: []itemFinish{
				{"test-1", "PASSED"},
				{"test-2", "INTERRUPTED"},
				{"suite-1", "FAILED"},
			},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// SIGTERM to the test binary: "signal: terminated"
			fixture: "sigterm.jsonl",
			wantFinishes: []itemFinish{
				{"test-1", "PASSED"},
				{"test-2", "INTERRUPTED"},
				{"suite-1", "FAILED"},
			},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// the stream ends while a test is running: no package event at all
			fixture: "eof.jsonl",
			wantFinishes: []itemFinish{
				{"test-1", "PASSED"},
				{"test-2", "INTERRUPTED"},
				{"suite-1", "INTERRUPTED"},
			},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// a test prints "signal: interrupt" itself, then the binary crashes: not an interrupt
			fixture:      "spoof.jsonl",
			wantFinishes: []itemFinish{{"suite-1", "FAILED"}},
			wantLaunch:   "FAILED",
		},
		{
			// go test's signal line glued to test output without a newline
			fixture:         "sig-partial.jsonl",
			wantFinishes:    []itemFinish{{"test-1", "INTERRUPTED"}, {"suite-1", "FAILED"}},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// SIGINT in TestMain after m.Run(): no test is open, the run is interrupted all the same
			fixture:         "sig-main.jsonl",
			wantFinishes:    []itemFinish{{"test-1", "PASSED"}, {"suite-1", "FAILED"}},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// the parent of failed subtests stays FAILED when a later subtest times out
			fixture: "sub.jsonl",
			wantFinishes: []itemFinish{
				{"test-2", "FAILED"},
				{"test-3", "FAILED"},
				{"test-4", "INTERRUPTED"},
				{"test-1", "FAILED"},
				{"suite-1", "FAILED"},
			},
			wantLaunch: "FAILED",
		},
		{
			// go test ./... with SIGTERM to two test binaries and a timeout in a third, interleaved
			fixture: "sig-multi.jsonl",
			wantFinishes: []itemFinish{
				{"test-2", "PASSED"},
				{"test-4", "PASSED"},
				{"test-1", "PASSED"},
				{"test-5", "INTERRUPTED"},
				{"suite-3", "FAILED"},
				{"test-3", "INTERRUPTED"},
				{"suite-2", "FAILED"},
				{"test-7", "INTERRUPTED"},
				{"test-6", "INTERRUPTED"},
				{"suite-1", "FAILED"},
			},
			wantInterrupted: true,
			wantLaunch:      "FAILED",
		},
		{
			// go test ./... with timeouts in two packages and ordinary failures in a third, interleaved
			fixture: "multi.jsonl",
			wantFinishes: []itemFinish{
				{"test-6", "FAILED"},
				{"test-7", "PASSED"},
				{"test-4", "PASSED"},
				{"test-5", "PASSED"},
				{"test-3", "FAILED"},
				{"test-8", "PASSED"},
				{"suite-3", "FAILED"},
				{"test-2", "PASSED"},
				{"test-1", "PASSED"},
				{"test-10", "INTERRUPTED"},
				{"test-9", "INTERRUPTED"},
				{"suite-2", "FAILED"},
				{"test-12", "INTERRUPTED"},
				{"test-11", "INTERRUPTED"},
				{"suite-1", "FAILED"},
			},
			wantLaunch: "FAILED",
		},
		{
			// no timeout and no signal: the package failed because of the test, which is left to the
			// suite's finish as before (the server closes it with the suite's status)
			fixture:      "goroutine-panic.jsonl",
			wantFinishes: []itemFinish{{"suite-1", "FAILED"}},
			wantLaunch:   "FAILED",
		},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			t.Parallel()

			srv, launchID, err := reportFixture(t, tt.fixture)
			if tt.wantInterrupted {
				require.ErrorIs(t, err, errRunInterrupted)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(
				t,
				"launch-uuid-1",
				launchID,
				"the launch is returned also for an interrupted run",
			)
			assert.Equal(t, tt.wantFinishes, srv.finishes(t))

			srv.mu.Lock()
			defer srv.mu.Unlock()
			require.Len(t, srv.launchFinish, 1, "the launch is finished the normal way")
			assert.Contains(t, srv.launchFinish[0], `"status":"`+tt.wantLaunch+`"`)
		})
	}
}

func TestReportTest2Json_InterruptedRunExitCode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	srv := newRecordingServer(t, "proj", false)
	for _, tc := range []struct {
		file        string
		qualityGate bool
	}{{"signal.jsonl", false}, {"signal.jsonl", true}, {"eof.jsonl", false}} {
		qualityGate := tc.qualityGate
		cmd, out := test2jsonCmd(
			srv.URL,
			filepath.Join("testdata", "interrupted", tc.file),
			&cli.BoolFlag{Name: "quality-gate-check", Value: qualityGate},
		)

		err := reportTest2Json(t.Context(), cmd)

		var exitErr cli.ExitCoder
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(
			t,
			exitCodeInterrupted,
			exitErr.ExitCode(),
			"%s, quality gate check: %v",
			tc.file,
			qualityGate,
		)
		assert.Contains(t, err.Error(), "interrupted")
		assert.Contains(
			t,
			out.String(),
			"launch-uuid-1",
			"the launch UUID is printed before the exit",
		)
	}

	// a timeout is a result of the tests, not an interrupt of the run
	cmd, _ := test2jsonCmd(srv.URL, filepath.Join("testdata", "interrupted", "timeout.jsonl"))
	require.NoError(t, reportTest2Json(t.Context(), cmd))
}

func TestCutOffOf(t *testing.T) {
	t.Parallel()

	tests := map[string]cutOff{
		"panic: test timed out after 1s\n": cutOffByTimeout,
		"signal: interrupt\n":              cutOffBySignal,
		"signal: terminated\n":             cutOffBySignal,
		"signal: killed\n":                 notCutOff, // usually the OOM killer: a failure
		"signal: segmentation fault\n":     notCutOff,
		"signal: abort trap\n":             notCutOff,
		// only the position tells these from go test's line, see TestReportLaunch_CutOffTests
		"    x_test.go:3: signal: interrupt\n": cutOffBySignal,
		"partialsignal: interrupt\n":           cutOffBySignal,
		"panic: boom\n":                        notCutOff,
	}
	for output, want := range tests {
		assert.Equal(t, want, cutOffOf(output), output)
	}
}

// A test that runs again (gotestsum --rerun-fails, retries on) and is cut off by the timeout in its
// rerun: the rerun is INTERRUPTED, as the error of the first run does not belong to it, and the reused
// parent stays FAILED because of a failed subtest of the first run that did not run again.
func TestReportLaunch_CutOffRerun(t *testing.T) {
	t.Parallel()

	line := func(action, test, output, outputType string) string {
		ev := map[string]string{
			"Time":    "2025-01-01T00:00:00Z",
			"Action":  action,
			"Package": "p",
		}
		optional := map[string]string{"Test": test, "Output": output, "OutputType": outputType}
		for k, v := range optional {
			if v != "" {
				ev[k] = v
			}
		}
		b, err := json.Marshal(ev)
		require.NoError(t, err)
		return string(b)
	}
	srv := newRecordingServer(t, "testproj", false)
	file := writeEvents(t, []string{
		// the first run: TestT/a reports an error, TestT/b fails without one
		line("run", "TestT", "", ""),
		line("run", "TestT/a", "", ""),
		line("output", "TestT/a", "    x_test.go:1: boom\n", "error"),
		line("fail", "TestT/a", "", ""),
		line("run", "TestT/b", "", ""),
		line("fail", "TestT/b", "", ""),
		line("fail", "TestT", "", ""),
		line("output", "", "FAIL\n", "frame"),
		line("fail", "", "", ""),
		// the rerun of TestT/a hangs until the timeout
		line("run", "TestT", "", ""),
		line("run", "TestT/a", "", ""),
		line("output", "TestT/a", "panic: test timed out after 1s\n", ""),
		line("output", "", "FAIL\tp\t1.0s\n", "frame"),
		line("fail", "", "", ""),
	})
	cfg := &clientConfig{URL: srv.URL, Project: "testproj", ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))

	require.NoError(t, err, "a timeout is a test result, not an interrupted run")
	assert.Equal(t, []itemFinish{
		{"test-2", "FAILED"},
		{"test-3", "FAILED"},
		{"test-1", "FAILED"},
		{"suite-1", "FAILED"},
		{"test-4", "INTERRUPTED"}, // the rerun of TestT/a
		{"test-1", "FAILED"},      // TestT, reused: TestT/b of the first run failed
		{"suite-1", "FAILED"},
	}, srv.finishes(t))
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Len(t, srv.launchFinish, 1)
	assert.Contains(t, srv.launchFinish[0], `"status":"FAILED"`)
}

// The reused parent reported an error itself in the first run, and its only failed subtest runs again
// and is cut off: the error of the first run does not make the parent FAILED in the rerun.
func TestReportLaunch_CutOffRerunOfParent(t *testing.T) {
	t.Parallel()

	line := func(action, test, output, outputType string) string {
		ev := map[string]string{
			"Time":    "2025-01-01T00:00:00Z",
			"Action":  action,
			"Package": "p",
		}
		optional := map[string]string{"Test": test, "Output": output, "OutputType": outputType}
		for k, v := range optional {
			if v != "" {
				ev[k] = v
			}
		}
		b, err := json.Marshal(ev)
		require.NoError(t, err)
		return string(b)
	}
	srv := newRecordingServer(t, "testproj", false)
	file := writeEvents(t, []string{
		// the first run: TestT reports an error, TestT/a fails
		line("run", "TestT", "", ""),
		line("output", "TestT", "    x_test.go:1: boom\n", "error"),
		line("run", "TestT/a", "", ""),
		line("fail", "TestT/a", "", ""),
		line("fail", "TestT", "", ""),
		line("output", "", "FAIL\n", "frame"),
		line("fail", "", "", ""),
		// the rerun of TestT/a hangs until the timeout
		line("run", "TestT", "", ""),
		line("run", "TestT/a", "", ""),
		line("output", "TestT/a", "panic: test timed out after 1s\n", ""),
		line("output", "", "FAIL\tp\t1.0s\n", "frame"),
		line("fail", "", "", ""),
	})
	cfg := &clientConfig{URL: srv.URL, Project: "testproj", ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))

	require.NoError(t, err, "a timeout is a test result, not an interrupted run")
	assert.Equal(t, []itemFinish{
		{"test-2", "FAILED"},
		{"test-1", "FAILED"},
		{"suite-1", "FAILED"},
		{"test-3", "INTERRUPTED"}, // the rerun of TestT/a
		{"test-1", "INTERRUPTED"}, // TestT, reused
		{"suite-1", "FAILED"},
	}, srv.finishes(t))
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Len(t, srv.launchFinish, 1)
	assert.Contains(t, srv.launchFinish[0], `"status":"FAILED"`)
}

// `report append` finishes the tests that are open at the end of the input as INTERRUPTED, but leaves
// the launch to whoever started it and keeps its exit code: the interrupted state is not reported.
func TestReportAppend_EndOfInputWithOpenItems(t *testing.T) {
	t.Parallel()

	srv := newAppendServer(t, launchStatusInProgress, launchBeforeEvents, false)
	file := writeEvents(t, []string{
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"output","package":"p","test":"TestA","output":"x\n"}`,
	})

	require.NoError(t, appendTo(t, srv, file, existingUUID))

	assert.Equal(
		t,
		[]itemFinish{{"test-1", "INTERRUPTED"}, {"suite-1", "INTERRUPTED"}},
		srv.finishes(t),
	)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Empty(t, srv.launchFinish, "the shared launch is not finished")
}

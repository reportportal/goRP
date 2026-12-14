package commands

import (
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
// timeout, no signal).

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
	file := filepath.Join("testdata", "interrupted", "signal.jsonl")

	for _, qualityGate := range []bool{false, true} {
		cmd, out := test2jsonCmd(
			srv.URL,
			file,
			&cli.BoolFlag{Name: "quality-gate-check", Value: qualityGate},
		)

		err := reportTest2Json(t.Context(), cmd)

		var exitErr cli.ExitCoder
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(
			t,
			exitCodeInterrupted,
			exitErr.ExitCode(),
			"also over the quality gate check: %v",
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
		"panic: test timed out after 1s\n":     cutOffByTimeout,
		"signal: interrupt\n":                  cutOffBySignal,
		"signal: terminated\n":                 cutOffBySignal,
		"signal: killed\n":                     notCutOff, // usually the OOM killer: a failure
		"signal: segmentation fault\n":         notCutOff,
		"signal: abort trap\n":                 notCutOff,
		"    x_test.go:3: signal: interrupt\n": notCutOff,
		"panic: boom\n":                        notCutOff,
	}
	for output, want := range tests {
		assert.Equal(t, want, cutOffOf(output), output)
	}
}

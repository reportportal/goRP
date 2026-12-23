package commands

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// statusReportCmd is reportCmd with --skipped-issue set.
func statusReportCmd(filePath string, reportEmpty, skippedIssue bool) *cli.Command {
	cmd := reportCmd(filePath, "launch", reportEmpty)
	for i, f := range cmd.Flags {
		if bf, ok := f.(*cli.BoolFlag); ok && bf.Name == "skipped-issue" {
			cmd.Flags[i] = &cli.BoolFlag{Name: "skipped-issue", Value: skippedIssue}
		}
	}
	return cmd
}

func runStatusReport(
	t *testing.T,
	cmd func(file string) *cli.Command,
	lines ...string,
) *hierarchyServer {
	t.Helper()
	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t, lines...)
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, cmd(file))
	require.NoError(t, err)
	return rec
}

// finishOf returns the finish body of the item with the given name.
func (rec *hierarchyServer) finishOf(t *testing.T, name string) map[string]any {
	t.Helper()
	id := rec.item(t, name).ID
	rec.mu.Lock()
	defer rec.mu.Unlock()
	body, ok := rec.finishes[id]
	require.Truef(t, ok, "item %q not finished", name)
	return body
}

func TestReportLaunch_SkippedTestWithoutIssueLeavesStatusToServer(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(t,
		func(file string) *cli.Command { return statusReportCmd(file, false, false) },
		event("run", "TestA"),
		event("skip", "TestA"),
		event("pass", ""),
	)

	test := rec.finishOf(t, "TestA")
	assert.Equal(t, "SKIPPED", test["status"])
	assert.Equal(t, map[string]any{"issueType": "NOT_ISSUE"}, test["issue"])
	assert.NotContains(t, rec.finishOf(t, "example/pkg"), "status")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	assert.NotContains(
		t,
		rec.launchFinish,
		"status",
		"the server computes FAILED from the skipped test",
	)
}

// A real Go 1.27 stream: TestA passes, its subtest TestA/s is skipped. ReportPortal computes a status
// from the direct children only, so TestA must be FAILED for the suite and the launch to be FAILED.
func TestReportLaunch_SkippedSubtestFailsParent(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(
		t,
		func(file string) *cli.Command { return statusReportCmd(file, false, true) },
		`{"Time":"2026-12-14T15:04:22.472999-05:00","Action":"start","Package":"bf/sub"}`,
		`{"Time":"2026-12-14T15:04:22.617594-05:00","Action":"run","Package":"bf/sub","Test":"TestA"}`,
		`{"Time":"2026-12-14T15:04:22.617672-05:00","Action":"output","Package":"bf/sub","Test":"TestA",`+
			`"Output":"=== RUN   TestA\n","OutputType":"frame"}`,
		`{"Time":"2026-12-14T15:04:22.617692-05:00","Action":"run","Package":"bf/sub","Test":"TestA/s"}`,
		`{"Time":"2026-12-14T15:04:22.617714-05:00","Action":"output","Package":"bf/sub","Test":"TestA/s",`+
			`"Output":"    sub_test.go:3: x\n"}`,
		`{"Time":"2026-12-14T15:04:22.617737-05:00","Action":"skip","Package":"bf/sub","Test":"TestA/s","Elapsed":0}`,
		`{"Time":"2026-12-14T15:04:22.617758-05:00","Action":"pass","Package":"bf/sub","Test":"TestA","Elapsed":0}`,
		`{"Time":"2026-12-14T15:04:22.619107-05:00","Action":"pass","Package":"bf/sub","Elapsed":0.146}`,
	)

	assert.Equal(t, "SKIPPED", rec.finishOf(t, "s")["status"])
	assert.Equal(t, "FAILED", rec.finishOf(t, "TestA")["status"])
	assert.NotContains(t, rec.finishOf(t, "bf/sub"), "status")
}

// Legacy items are flat: a test is not the parent of its subtests in ReportPortal, so a skipped
// subtest does not change the status of the test.
func TestReportLaunch_LegacyItemsKeepParentStatus(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(t,
		func(file string) *cli.Command {
			cmd := statusReportCmd(file, false, true)
			require.NoError(t, cmd.Set("legacy-test-items", "true"))
			return cmd
		},
		event("run", "TestA"),
		event("run", "TestA/s"),
		event("skip", "TestA/s"),
		event("pass", "TestA"),
		event("pass", ""),
	)

	assert.Equal(t, "SKIPPED", rec.finishOf(t, "TestA/s")["status"])
	assert.Equal(t, "PASSED", rec.finishOf(t, "TestA")["status"])
}

// The test statuses are kept per package: a failed test in one package doesn't hide that another package
// failed on its own.
func TestReportLaunch_PackageFailuresArePerPackage(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(t,
		func(file string) *cli.Command { return statusReportCmd(file, false, true) },
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"a","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"fail","package":"a","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:02Z","action":"fail","package":"a"}`,
		`{"time":"2025-01-01T00:00:03Z","action":"run","package":"b","test":"TestB"}`,
		`{"time":"2025-01-01T00:00:04Z","action":"pass","package":"b","test":"TestB"}`,
		`{"time":"2025-01-01T00:00:05Z","action":"fail","package":"b"}`,
	)

	assert.NotContains(t, rec.finishOf(t, "a"), "status", "the failed test makes the suite FAILED")
	assert.Equal(
		t,
		"FAILED",
		rec.finishOf(t, "b")["status"],
		"TestMain-like failure of the package",
	)
}

// An empty package with --reportEmptyPkg that go test skips ("no test files") is finished without a
// status, so ReportPortal stores PASSED.
func TestReportLaunch_EmptySkippedPackage(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(t,
		func(file string) *cli.Command { return statusReportCmd(file, true, true) },
		event("start", ""),
		event("skip", ""),
	)

	assert.NotContains(t, rec.finishOf(t, "example/pkg"), "status")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	assert.NotContains(t, rec.launchFinish, "status")
}

// A real Go 1.27 stream of a package that can't be built: the build events come first, without a time.
func TestReportLaunch_BuildFailureSuite(t *testing.T) {
	t.Parallel()

	rec := runStatusReport(
		t,
		func(file string) *cli.Command { return statusReportCmd(file, false, true) },
		`{"ImportPath":"bf/bad [bf/bad.test]","Action":"build-output","Output":"# bf/bad [bf/bad.test]\n"}`,
		`{"ImportPath":"bf/bad [bf/bad.test]","Action":"build-output","Output":"bad/bad_test.go:3:27: undefined: undefined\n"}`,
		`{"ImportPath":"bf/bad [bf/bad.test]","Action":"build-fail"}`,
		`{"Time":"2026-12-14T15:04:22.399213-05:00","Action":"start","Package":"bf/bad"}`,
		`{"Time":"2026-12-14T15:04:22.399277-05:00","Action":"output","Package":"bf/bad",`+
			`"Output":"FAIL\tbf/bad [build failed]\n","OutputType":"frame"}`,
		`{"Time":"2026-12-14T15:04:22.399287-05:00","Action":"fail","Package":"bf/bad","Elapsed":0,`+
			`"FailedBuild":"bf/bad [bf/bad.test]"}`,
	)

	start, err := time.Parse(time.RFC3339Nano, "2026-12-14T15:04:22.399213-05:00")
	require.NoError(t, err)
	suite := rec.item(t, "bf/bad")
	assert.Equal(t, "FAILED", rec.finishOf(t, "bf/bad")["status"])

	rec.mu.Lock()
	defer rec.mu.Unlock()
	launchStart, err := time.Parse(time.RFC3339Nano, rec.launchStart["startTime"].(string))
	require.NoError(t, err)
	assert.True(
		t,
		launchStart.Equal(start),
		"the launch starts at the first event with a time, got %v",
		launchStart,
	)
	assert.NotContains(t, rec.launchFinish, "status")

	// master's design: the build output is one ERROR log of the suite; the "[build failed]" frame
	// arrives before the suite exists and is a log of the launch
	var suiteLogs, launchLogs []string
	for _, l := range rec.logs {
		switch l["itemUuid"] {
		case suite.ID:
			suiteLogs = append(suiteLogs, l["level"].(string)+" "+l["message"].(string))
		case nil:
			launchLogs = append(launchLogs, l["message"].(string))
		default:
			t.Errorf("log of an unexpected item: %v", l)
		}
	}
	assert.Equal(t, []string{
		"ERROR # bf/bad [bf/bad.test]\nbad/bad_test.go:3:27: undefined: undefined\n",
	}, suiteLogs, "the build output is logged to the suite")
	assert.Equal(t, []string{"FAIL\tbf/bad [build failed]\n"}, launchLogs)
}

func TestReportLaunch_LaunchStatusFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		flag       string // value of --launch-status; empty: not given
		wantStatus any    // status in the launch finish; nil: none sent
	}{
		{name: "not given", flag: "", wantStatus: nil},
		{name: "passed", flag: "PASSED", wantStatus: "PASSED"},
		{name: "case-insensitive", flag: " failed ", wantStatus: "FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := runStatusReport(t,
				func(file string) *cli.Command { return launchStatusCmd(file, tt.flag) },
				event("run", "TestA"),
				event("skip", "TestA"),
				event("pass", ""),
			)

			assert.NotContains(
				t,
				rec.finishOf(t, "example/pkg"),
				"status",
				"suites never get the forced status",
			)
			rec.mu.Lock()
			defer rec.mu.Unlock()
			assert.Equal(t, tt.wantStatus, rec.launchFinish["status"])
		})
	}
}

func TestReportLaunch_InvalidLaunchStatusSendsNothing(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t, event("run", "TestA"), event("pass", "TestA"), event("pass", ""))
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, launchStatusCmd(file, "CANCELED"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid --launch-status "CANCELED"`)
	assert.Contains(
		t,
		err.Error(),
		"PASSED, FAILED, STOPPED, SKIPPED, INTERRUPTED, CANCELLED, INFO, WARN", //nolint:misspell // the server spelling
	)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	assert.Nil(t, rec.launchStart, "no launch must be started")
	assert.Empty(t, rec.items)
	assert.Empty(t, rec.logs)
}

// launchStatusCmd is reportCmd with --launch-status set (when value is not empty).
func launchStatusCmd(filePath, value string) *cli.Command {
	cmd := reportCmd(filePath, "launch", false)
	cmd.Flags = append(cmd.Flags, &cli.StringFlag{Name: "launch-status", Value: value})
	return cmd
}

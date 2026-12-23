package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedItem is a test item start as seen by hierarchyServer.
type recordedItem struct {
	ID       string
	ParentID string // empty for a root item
	Body     map[string]any
}

// hierarchyServer is a ReportPortal fake that gives every started item its own ID and records the
// requests, so tests can check the reported hierarchy and request bodies.
type hierarchyServer struct {
	mu       sync.Mutex
	items    []recordedItem
	finishes map[string]map[string]any // item ID -> finish body
	// finishStatuses are the statuses an item was finished with, in order (a reused item is finished
	// more than once)
	finishStatuses map[string][]string
	launchStart    map[string]any
	// launchFinish is the body of the launch finish request
	launchFinish map[string]any
	// logs are the reported log entries, in the order the batches arrived
	logs []map[string]any
	// rejectLogs makes the server answer every log the way ReportPortal rejects one: inside a 201
	rejectLogs bool
}

func newHierarchyServer(t *testing.T, project string) (*hierarchyServer, *httptest.Server) {
	t.Helper()
	rec := &hierarchyServer{
		finishes:       map[string]map[string]any{},
		finishStatuses: map[string][]string{},
	}
	decode := func(r *http.Request) map[string]any {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		return body
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/"+project+"/launch", func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.launchStart = decode(r)
		rec.mu.Unlock()
		reply(w, map[string]string{"id": "launch-1"})
	})
	mux.HandleFunc(
		"PUT /api/v2/"+project+"/launch/launch-1/finish",
		func(w http.ResponseWriter, r *http.Request) {
			rec.mu.Lock()
			rec.launchFinish = decode(r)
			rec.mu.Unlock()
			reply(
				w,
				map[string]string{"id": "launch-1", "link": "http://rp.example/ui/#launches/all/1"},
			)
		},
	)
	mux.HandleFunc("POST /api/v2/"+project+"/item/", func(w http.ResponseWriter, r *http.Request) {
		body := decode(r)
		rec.mu.Lock()
		id := fmt.Sprintf("item-%d", len(rec.items)+1)
		rec.items = append(rec.items, recordedItem{
			ID:       id,
			ParentID: strings.TrimPrefix(r.URL.Path, "/api/v2/"+project+"/item/"),
			Body:     body,
		})
		rec.mu.Unlock()
		reply(w, map[string]string{"id": id})
	})
	mux.HandleFunc(
		"PUT /api/v2/"+project+"/item/{id}",
		func(w http.ResponseWriter, r *http.Request) {
			body := decode(r)
			rec.mu.Lock()
			rec.finishes[r.PathValue("id")] = body
			status, _ := body["status"].(string)
			rec.finishStatuses[r.PathValue("id")] = append(
				rec.finishStatuses[r.PathValue("id")],
				status,
			)
			rec.mu.Unlock()
			reply(w, map[string]string{"message": "finished"})
		},
	)
	mux.HandleFunc("POST /api/v2/"+project+"/log", func(w http.ResponseWriter, r *http.Request) {
		var batch []map[string]any
		require.NoError(t, json.Unmarshal([]byte(r.FormValue("json_request_part")), &batch))
		rec.mu.Lock()
		rec.logs = append(rec.logs, batch...)
		reject := rec.rejectLogs
		rec.mu.Unlock()
		responses := make([]map[string]string, 0, len(batch))
		for i := range batch {
			if reject {
				responses = append(responses, map[string]string{
					"message":    "com.epam.ReportPortalException: rejected\n\tat com.epam.Some.method(Some.java:1)",
					"stackTrace": "ReportPortalException: rejected",
				})
				continue
			}
			responses = append(responses, map[string]string{"id": fmt.Sprintf("log-%d", i)})
		}
		reply(w, map[string]any{"responses": responses})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return rec, srv
}

// item returns the recorded start of the item with the given name.
func (rec *hierarchyServer) item(t *testing.T, name string) recordedItem {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, it := range rec.items {
		if it.Body["name"] == name {
			return it
		}
	}
	require.Failf(t, "item not reported", "no item named %q", name)
	return recordedItem{}
}

func writeEventLines(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func event(action, test string) string {
	if test == "" {
		return fmt.Sprintf(
			`{"time":"2025-01-01T00:00:00Z","action":%q,"package":"example/pkg"}`,
			action,
		)
	}
	return fmt.Sprintf(
		`{"time":"2025-01-01T00:00:00Z","action":%q,"package":"example/pkg","test":%q}`,
		action,
		test,
	)
}

func TestReportLaunch_TestsAreStepsAndSubtestsNest(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t,
		event("run", "TestTable"),
		event("run", "TestTable/a"),
		event("run", "TestTable/a/deep"),
		event("pass", "TestTable/a/deep"),
		event("pass", "TestTable/a"),
		event("run", "TestTable/b"),
		event("fail", "TestTable/b"),
		event("fail", "TestTable"),
		event("run", "TestPlain"),
		event("pass", "TestPlain"),
		event("fail", ""),
	)

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, link, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))
	require.NoError(t, err)
	assert.Equal(
		t,
		"http://rp.example/ui/#launches/all/1",
		link,
		"the server's launch link is returned",
	)

	suite := rec.item(t, "example/pkg")
	assert.Equal(t, "SUITE", suite.Body["type"])

	table := rec.item(t, "TestTable")
	assert.Equal(t, suite.ID, table.ParentID, "a top-level test is a child of the package suite")

	a := rec.item(t, "a")
	assert.Equal(t, table.ID, a.ParentID, "a subtest is a child of its parent test")
	assert.Equal(
		t,
		"example/pkg/TestTable/a",
		a.Body["testCaseId"],
		"the identity keeps the full test path",
	)

	deep := rec.item(t, "deep")
	assert.Equal(t, a.ID, deep.ParentID, "a nested subtest is a child of its own parent")

	b := rec.item(t, "b")
	assert.Equal(t, table.ID, b.ParentID)

	plain := rec.item(t, "TestPlain")
	assert.Equal(t, suite.ID, plain.ParentID)

	// ReportPortal counts executions only for STEP items, so every test must be a STEP.
	for _, it := range []recordedItem{table, a, deep, b, plain} {
		assert.Equal(t, "STEP", it.Body["type"], "item %v", it.Body["name"])
		assert.Equal(t, true, it.Body["hasStats"], "item %v", it.Body["name"])
	}
}

// --legacy-test-items keeps the old shape: every test, subtests included, is a TEST under the suite.
func TestReportLaunch_LegacyTestItems(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t,
		event("run", "TestTable"),
		event("run", "TestTable/a"),
		event("run", "TestTable/a/deep"),
		event("pass", "TestTable/a/deep"),
		event("pass", "TestTable/a"),
		event("pass", "TestTable"),
		event("pass", ""),
	)

	cmd := reportCmd(file, "launch", false)
	require.NoError(t, cmd.Set("legacy-test-items", "true"))
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, cmd)
	require.NoError(t, err)

	suite := rec.item(t, "example/pkg")
	assert.Equal(t, "SUITE", suite.Body["type"])
	for _, name := range []string{"TestTable", "TestTable/a", "TestTable/a/deep"} {
		it := rec.item(t, name)
		assert.Equal(t, suite.ID, it.ParentID, "%s is flat under the suite", name)
		assert.Equal(t, "TEST", it.Body["type"], name)
		assert.Equal(t, "example/pkg/"+name, it.Body["testCaseId"], "the identity is unchanged")
	}
}

// A repeated run of a legacy item is a retry of its previous run. No legacy item has children, so a
// test with subtests is a retry like any other instead of an item that is reused.
func TestReportLaunch_LegacyTestItems_RepeatedRunsAreRetries(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	cmd := retriesCmd(t, "count2.jsonl", true, false)
	require.NoError(t, cmd.Set("legacy-test-items", "true"))
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, cmd)
	require.NoError(t, err)

	suite := rec.runs(retriesFlaky)
	require.Len(t, suite, 1)
	for _, test := range []string{
		"/TestFlaky", "/TestStable", "/TestParallel", "/TestTable", "/TestTable/ok", "/TestTable/flaky",
	} {
		for _, run := range requireRetryChain(t, rec, retriesFlaky+test, 2) {
			assert.Equal(t, suite[0].ID, run.ParentID, "%s is flat under the suite", test)
			assert.Equal(t, "TEST", run.Body["type"], test)
			assert.Equal(t, test[1:], run.Body["name"], "%s is named by its full name", test)
		}
	}
	assert.Equal(t, []string{"FAILED"}, rec.finishStatuses[suite[0].ID],
		"the latest runs passed, so the package failed on its own")
	assert.NotContains(t, rec.launchFinish, "status", "the server computes it")
}

// The parameters of "key=value" subtests come from the test names, not from the shape of the items:
// legacy items have them too, those of the tests they are subtests of included.
func TestReportLaunch_LegacyTestItems_SubtestParameters(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	cmd := reportCmd(filepath.Join("testdata", "params", "params.jsonl"), "launch", false)
	require.NoError(t, cmd.Set("legacy-test-items", "true"))
	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, cmd)
	require.NoError(t, err)

	const test = "example.com/params/p/TestParams"
	suite := rec.runs("example.com/params/p")
	require.Len(t, suite, 1)
	for codeRef, want := range map[string][]any{
		test:          nil,
		test + "/n=1": {map[string]any{"key": "n", "value": "1"}},
		test + "/cache=ram/pages=16/plain": {
			map[string]any{"key": "cache", "value": "ram"},
			map[string]any{"key": "pages", "value": "16"},
		},
		test + "/not_a_parameter": nil,
	} {
		runs := rec.runs(codeRef)
		require.Len(t, runs, 1, codeRef)
		assert.Equal(t, suite[0].ID, runs[0].ParentID, codeRef)
		assert.Equal(t, "TEST", runs[0].Body["type"], codeRef)
		assert.Equal(t, strings.TrimPrefix(codeRef, "example.com/params/p/"), runs[0].Body["name"])
		params, _ := runs[0].Body["parameters"].([]any)
		assert.Equal(t, want, params, codeRef)
	}
}

func TestReportLaunch_SkippedTest(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		skippedIssue bool
		wantIssue    any
	}{
		{name: "skipped tests stay To Investigate by default", skippedIssue: true, wantIssue: nil},
		{
			name:         "skipped tests are No Defect with --skipped-issue=false",
			skippedIssue: false,
			wantIssue:    map[string]any{"issueType": "NOT_ISSUE"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec, srv := newHierarchyServer(t, "proj")
			file := writeEventLines(t,
				event("run", "TestSkip"),
				event("skip", "TestSkip"),
				event("pass", ""),
			)
			cmd := reportCmd(file, "launch", false)
			require.NoError(t, cmd.Set("skipped-issue", fmt.Sprint(tc.skippedIssue)))

			cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
			_, _, err := reportLaunch(t.Context(), cfg, cmd)
			require.NoError(t, err)

			skipped := rec.item(t, "TestSkip")
			rec.mu.Lock()
			finish := rec.finishes[skipped.ID]
			rec.mu.Unlock()
			require.NotNil(t, finish, "the skipped test must be finished by the reporter")
			assert.Equal(t, "SKIPPED", finish["status"])
			assert.Equal(t, tc.wantIssue, finish["issue"])

			assert.Contains(t, rec.launchStart["attributes"], map[string]any{
				"key": "skippedIssue", "value": fmt.Sprint(tc.skippedIssue), "system": true,
			})
		})
	}
}

func TestReportLaunch_SystemAttributes(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"), event("pass", ""))
	cmd := reportCmd(file, "launch", false)
	require.NoError(t, cmd.Set("attr", "build:42"))

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, cmd)
	require.NoError(t, err)

	attrs, ok := rec.launchStart["attributes"].([]any)
	require.True(t, ok)
	byKey := map[string]map[string]any{}
	for _, a := range attrs {
		m, isMap := a.(map[string]any)
		require.True(t, isMap)
		key, _ := m["key"].(string)
		byKey[key] = m
	}
	assert.Equal(t, "42", byKey["build"]["value"], "user attributes are kept")
	assert.NotEqual(t, true, byKey["build"]["system"], "user attributes are not system attributes")
	for _, key := range []string{"agent", "os", "go"} {
		require.Contains(t, byKey, key)
		assert.Equal(t, true, byKey[key]["system"], "%s is a system attribute", key)
	}
	assert.True(t, strings.HasPrefix(byKey["agent"]["value"].(string), "gorp|"))
}

func TestTest2JSON_PrintsLaunchLink(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no ~/.gorp

	_, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t, event("run", "TestOne"), event("pass", "TestOne"), event("pass", ""))
	cmd, out := test2jsonCmd(srv.URL, file)

	require.NoError(t, reportTest2Json(t.Context(), cmd))
	assert.Contains(t, out.String(), "ReportPortal Launch: http://rp.example/ui/#launches/all/1")
}

func TestReportLaunch_SubtestParentMustBeRunning(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t,
		event("run", "TestX"),
		// t.Run("c") finishes, then a sibling t.Run("c/d") runs: "TestX/c/d" is not a child of "c"
		event("run", "TestX/c"),
		event("pass", "TestX/c"),
		event("run", "TestX/c/d"),
		event("pass", "TestX/c/d"),
		// t.Run("a") calls t.Parallel() and pauses, then a sibling t.Run("a/b") runs
		event("run", "TestX/a"),
		event("pause", "TestX/a"),
		event("run", "TestX/a/b"),
		event("pass", "TestX/a/b"),
		event("cont", "TestX/a"),
		// a real subtest of the resumed "a"
		event("run", "TestX/a/real"),
		event("pass", "TestX/a/real"),
		event("pass", "TestX/a"),
		event("pass", "TestX"),
		event("pass", ""),
	)

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))
	require.NoError(t, err)

	x := rec.item(t, "TestX")
	assert.Equal(
		t,
		x.ID,
		rec.item(t, "c/d").ParentID,
		"a sibling named like a finished test is not its child",
	)
	assert.Equal(
		t,
		x.ID,
		rec.item(t, "a/b").ParentID,
		"a sibling named like a paused test is not its child",
	)
	assert.Equal(
		t,
		rec.item(t, "a").ID,
		rec.item(t, "real").ParentID,
		"a resumed test can have subtests",
	)
}

// TestReportLaunch_AmbiguousSubtestParent replays the real "go test -json" stream of parallel siblings
// "a" and "a/b" that both resumed when "TestX/a/b/c" starts. It is the same whether "a" called
// t.Run("b/c") or "a/b" called t.Run("c"), so the longest running prefix is the parent: every test
// case is still counted once, as a leaf.
func TestReportLaunch_AmbiguousSubtestParent(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t,
		event("run", "TestX"),
		event("run", "TestX/a"),
		event("pause", "TestX/a"),
		event("run", "TestX/a/b"),
		event("pause", "TestX/a/b"),
		event("cont", "TestX/a"),
		event("cont", "TestX/a/b"),
		event("run", "TestX/a/b/c"),
		event("pass", "TestX/a/b/c"),
		event("pass", "TestX/a"),
		event("pass", "TestX/a/b"),
		event("pass", "TestX"),
		event("pass", ""),
	)

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))
	require.NoError(t, err)

	x := rec.item(t, "TestX")
	assert.Equal(t, x.ID, rec.item(t, "a").ParentID)
	assert.Equal(t, x.ID, rec.item(t, "a/b").ParentID)
	assert.Equal(t, rec.item(t, "a/b").ID, rec.item(t, "c").ParentID)
}

// TestReportLaunch_SubtestParentHasNoRunningSubtest checks that a running test with a running subtest
// is not a parent candidate: it is blocked in t.Run, so "TestX/a/b/c" can only be t.Run("b/c") of "a".
func TestReportLaunch_SubtestParentHasNoRunningSubtest(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	file := writeEventLines(t,
		event("run", "TestX"),
		event("run", "TestX/a"),
		event("pause", "TestX/a"),
		event("run", "TestX/a/b"),
		event("pause", "TestX/a/b"),
		event("cont", "TestX/a"),
		event("cont", "TestX/a/b"),
		// "a/b" runs a subtest and waits for it
		event("run", "TestX/a/b/z"),
		event("run", "TestX/a/b/c"),
		event("pass", "TestX/a/b/c"),
		event("pass", "TestX/a/b/z"),
		event("pass", "TestX/a"),
		event("pass", "TestX/a/b"),
		event("pass", "TestX"),
		event("pass", ""),
	)

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", false))
	require.NoError(t, err)

	assert.Equal(t, rec.item(t, "a/b").ID, rec.item(t, "z").ParentID)
	assert.Equal(t, rec.item(t, "a").ID, rec.item(t, "b/c").ParentID)
}

func TestReportLaunch_PackageWithoutTestFilesWithReportEmpty(t *testing.T) {
	t.Parallel()

	rec, srv := newHierarchyServer(t, "proj")
	// before Go 1.20 a package without test files produced a lone "skip" with no "start"
	file := writeEventLines(
		t,
		event("skip", ""),
		`{"time":"2025-01-01T00:00:00Z","action":"start","package":"example/other"}`,
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"example/other","test":"TestOne"}`,
		`{"time":"2025-01-01T00:00:00Z","action":"pass","package":"example/other","test":"TestOne"}`,
		`{"time":"2025-01-01T00:00:00Z","action":"pass","package":"example/other"}`,
	)

	cfg := &clientConfig{URL: srv.URL, Project: "proj", ApiKey: "tok"}
	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "launch", true))
	require.NoError(t, err, "a package-level skip without a suite must not interrupt the launch")
	assert.Equal(
		t,
		"SUITE",
		rec.item(t, "example/other").Body["type"],
		"the other package is still reported",
	)
}

package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	gorppkg "github.com/reportportal/goRP/v6/pkg/gorp"
)

// startBodies records the start and finish requests of launches and items, decoded.
type startBodies struct {
	mu            sync.Mutex
	launchStarts  []map[string]any
	launchFinish  []map[string]any
	itemStarts    []map[string]any
	itemFinishes  []map[string]any
	itemFinishURL []string
	logBodies     []string
}

func newStartBodiesServer(t *testing.T, project string) (*httptest.Server, *startBodies) {
	t.Helper()

	rec := &startBodies{}
	decode := func(r *http.Request) map[string]any {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		return body
	}
	reply := func(w http.ResponseWriter, body map[string]string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}

	prefix := "/api/v2/" + project
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/launch", func(w http.ResponseWriter, r *http.Request) {
		body := decode(r)
		rec.mu.Lock()
		rec.launchStarts = append(rec.launchStarts, body)
		rec.mu.Unlock()
		reply(w, map[string]string{"id": "launch-uuid-1"})
	})
	mux.HandleFunc("PUT "+prefix+"/launch/", func(w http.ResponseWriter, r *http.Request) {
		body := decode(r)
		rec.mu.Lock()
		rec.launchFinish = append(rec.launchFinish, body)
		rec.mu.Unlock()
		reply(w, map[string]string{"id": "launch-uuid-1"})
	})
	mux.HandleFunc("POST "+prefix+"/item/", func(w http.ResponseWriter, r *http.Request) {
		body := decode(r)
		rec.mu.Lock()
		rec.itemStarts = append(rec.itemStarts, body)
		id := fmt.Sprintf("item-%d", len(rec.itemStarts))
		rec.mu.Unlock()
		reply(w, map[string]string{"id": id})
	})
	mux.HandleFunc("PUT "+prefix+"/item/", func(w http.ResponseWriter, r *http.Request) {
		body := decode(r)
		rec.mu.Lock()
		rec.itemFinishes = append(rec.itemFinishes, body)
		rec.itemFinishURL = append(rec.itemFinishURL, r.URL.Path)
		rec.mu.Unlock()
		reply(w, map[string]string{"message": "finished"})
	})
	mux.HandleFunc("POST "+prefix+"/log", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.logBodies = append(rec.logBodies, string(b))
		rec.mu.Unlock()
		reply(w, map[string]string{"id": "log-1"})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, rec
}

// utf16Units is the length the server measures: UTF-16 code units.
func utf16Units(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// assertCut checks that s was cut to limit UTF-16 units and marked: an emoji (two units) that doesn't
// fit whole leaves one unit unused.
func assertCut(t *testing.T, s string, limit int) {
	t.Helper()

	assert.LessOrEqual(t, utf16Units(s), limit)
	assert.GreaterOrEqual(t, utf16Units(s), limit-1)
	assert.True(t, strings.HasSuffix(s, "..."), "no mark: %q", s)
}

// manyAttrArgs returns n --attr values; the first has a value of longValue x.
func manyAttrArgs(n, longValue int) []string {
	args := []string{"showcase-1:" + strings.Repeat("x", longValue)}
	for i := 2; i <= n; i++ {
		args = append(args, fmt.Sprintf("showcase-%d:value-%d", i, i))
	}
	return args
}

// attributesOf returns the attributes of a request body, split into the user's and the system ones
// (key -> value).
func attributesOf(t *testing.T, body map[string]any) ([]map[string]any, map[string]string) {
	t.Helper()

	raw, ok := body["attributes"].([]any)
	require.True(t, ok, "attributes: %v", body["attributes"])
	var user []map[string]any
	system := map[string]string{}
	for _, a := range raw {
		m := a.(map[string]any)
		if m["system"] == true {
			system[m["key"].(string)] = m["value"].(string)
			continue
		}
		user = append(user, m)
	}
	return user, system
}

// captureLogs sends the default logger, at debug level, to a buffer until the test ends. Tests that
// use it must not be parallel: the default logger is global.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(
		slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestLimitAttributes(t *testing.T) {
	t.Parallel()

	user := parseAttributes(manyAttrArgs(300, 600))
	system := gorppkg.SystemAttributes("gorp", strings.Repeat("v", 200))

	got := limitAttributes(user, system)

	require.Len(t, got, gorppkg.MaxAttributes)
	assert.Equal(t, gorppkg.MaxAttributeLength, utf16Units(got[0].Value), "long value cut")
	assert.True(t, strings.HasSuffix(got[0].Value, "..."))
	assert.Equal(t, system, got[len(got)-len(system):], "system attributes kept at the end, uncut")
	assert.Equal(
		t,
		"showcase-253",
		got[gorppkg.MaxAttributes-len(system)-1].GetKey(),
		"the last user one kept",
	)
	assert.Len(t, user, 300, "input not modified")

	assert.Nil(t, limitAttributes(nil, nil))
	assert.Equal(t, system, limitAttributes(nil, system))
}

// A 2000-character test name, its IDs and a long launch name are cut to what the server accepts,
// counted in UTF-16 units; the test is still finished, so the uncut name is what the reporter tracks.
func TestReportLaunch_CutsNamesAndBoundsIDs(t *testing.T) {
	t.Parallel()

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	// an emoji is two UTF-16 units: 2000 units are 1000 emoji, which a count of runes lets through
	testName := "TestLongName_" + strings.Repeat("😀", 1000)
	pkg := "example/" + strings.Repeat("p", 1500)
	launchName := strings.Repeat("😀", 200)
	file := writeEvents(t, []string{
		fmt.Sprintf(
			`{"time":"2025-01-01T00:00:00Z","action":"run","package":%q,"test":%q}`,
			pkg,
			testName,
		),
		fmt.Sprintf(
			`{"time":"2025-01-01T00:00:01Z","action":"output","package":%q,"test":%q,"output":"hi\n"}`,
			pkg,
			testName,
		),
		fmt.Sprintf(
			`{"time":"2025-01-01T00:00:02Z","action":"pass","package":%q,"test":%q}`,
			pkg,
			testName,
		),
		fmt.Sprintf(`{"time":"2025-01-01T00:00:03Z","action":"pass","package":%q}`, pkg),
	})
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, launchName, false))
	require.NoError(t, err)

	require.Len(t, rec.launchStarts, 1)
	assertCut(t, rec.launchStarts[0]["name"].(string), gorppkg.MaxLaunchNameLength)

	require.Len(t, rec.itemStarts, 2)
	suite, test := rec.itemStarts[0], rec.itemStarts[1]
	assertCut(t, suite["name"].(string), gorppkg.MaxItemNameLength)
	testItemName := test["name"].(string)
	assertCut(t, testItemName, gorppkg.MaxItemNameLength)
	assert.True(t, strings.HasPrefix(testItemName, "TestLongName_😀"))

	testID := pkg + "/" + testName
	assert.Equal(t, gorppkg.BoundedID(testID, gorppkg.MaxUniqueIDLength), test["uniqueId"])
	assert.LessOrEqual(t, utf16Units(test["uniqueId"].(string)), gorppkg.MaxUniqueIDLength)
	assert.Equal(t, gorppkg.BoundedID(testID, gorppkg.MaxTestCaseIDLength), test["testCaseId"])
	assert.LessOrEqual(t, utf16Units(test["testCaseId"].(string)), gorppkg.MaxTestCaseIDLength)
	assert.Equal(t, testID, test["codeRef"], "the server has no limit for codeRef")

	// the test and the suite are found again and finished
	assert.Equal(
		t,
		[]string{"/api/v2/proj/item/item-2", "/api/v2/proj/item/item-1"},
		rec.itemFinishURL,
	)
}

// Short names and IDs go out as given.
func TestReportLaunch_ShortNamesUnchanged(t *testing.T) {
	t.Parallel()

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	file := writeEvents(t, []string{
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"pass","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:02Z","action":"pass","package":"p"}`,
	})
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(file, "my-launch", false))
	require.NoError(t, err)

	assert.Equal(t, "my-launch", rec.launchStarts[0]["name"])
	require.Len(t, rec.itemStarts, 2)
	assert.Equal(t, "p", rec.itemStarts[0]["name"])
	assert.Equal(t, "TestA", rec.itemStarts[1]["name"])
	assert.Equal(t, "p/TestA", rec.itemStarts[1]["uniqueId"])
	assert.Equal(t, "p/TestA", rec.itemStarts[1]["testCaseId"])
}

// 300 --attr plus the system attributes: 256 are sent, all system ones among them, with a warning.
// Not parallel: it captures the default logger.
func TestReportLaunch_LimitsAttributes(t *testing.T) {
	logs := captureLogs(t)

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	file := writeEvents(t, []string{
		`{"time":"2025-01-01T00:00:00Z","action":"run","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:01Z","action":"pass","package":"p","test":"TestA"}`,
		`{"time":"2025-01-01T00:00:02Z","action":"pass","package":"p"}`,
	})
	cmd := reportCmd(file, "launch", false)
	for _, a := range manyAttrArgs(300, 600) {
		require.NoError(t, cmd.Set("attr", a))
	}
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, cmd)
	require.NoError(t, err)

	require.Len(t, rec.launchStarts, 1)
	raw := rec.launchStarts[0]["attributes"].([]any)
	assert.Len(t, raw, gorppkg.MaxAttributes)
	user, system := attributesOf(t, rec.launchStarts[0])
	assert.Equal(
		t,
		[]string{"agent", "go", "os", gorppkg.SkippedIssueAttributeKey},
		sortedKeys(system),
	)
	assert.Len(t, user, gorppkg.MaxAttributes-len(system))
	assert.Equal(t, "showcase-1", user[0]["key"])
	assert.Equal(t, gorppkg.MaxAttributeLength, utf16Units(user[0]["value"].(string)))

	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "too many attributes")
	assert.Contains(t, logs.String(), "dropped=48")
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// Not parallel: it captures the default logger.
func TestStartLaunchStep_Limits(t *testing.T) {
	logs := captureLogs(t)

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	var buf bytes.Buffer
	cmd := stepCmd(&buf, []cli.Flag{
		&cli.StringFlag{Name: "name", Value: strings.Repeat("😀", 200)},
		&cli.StringFlag{Name: "mode", Value: "DEFAULT"},
		&cli.StringFlag{Name: "description"},
		&cli.StringSliceFlag{Name: "attr", Value: manyAttrArgs(300, 600)},
	})

	_, err := startLaunchStep(t.Context(), stepCfg(srv.URL, project), cmd)
	require.NoError(t, err)

	require.Len(t, rec.launchStarts, 1)
	body := rec.launchStarts[0]
	assertCut(t, body["name"].(string), gorppkg.MaxLaunchNameLength)
	assert.Contains(
		t,
		logs.String(),
		`level=DEBUG msg="name cut to the server limit" kind=launch limit=256`,
	)
	assert.Len(t, body["attributes"], gorppkg.MaxAttributes)
	user, system := attributesOf(t, body)
	assert.Equal(t, []string{"agent", "go", "os"}, sortedKeys(system))
	assert.Equal(t, gorppkg.MaxAttributeLength, utf16Units(user[0]["value"].(string)))
	assert.Contains(t, logs.String(), "too many attributes")
}

func TestStartTestStep_Limits(t *testing.T) {
	t.Parallel()

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	testCaseID := strings.Repeat("c", 2000)
	var buf bytes.Buffer
	cmd := stepCmd(&buf, []cli.Flag{
		&cli.StringFlag{Name: "launch-uuid", Value: "launch-uuid-1"},
		&cli.StringFlag{Name: "name", Value: strings.Repeat("😀", 1000)},
		&cli.StringFlag{Name: "type", Value: "STEP"},
		&cli.StringFlag{Name: "parent-uuid"},
		&cli.StringFlag{Name: "description"},
		&cli.StringFlag{Name: "code-ref"},
		&cli.StringFlag{Name: "test-case-id", Value: testCaseID},
		&cli.StringSliceFlag{Name: "param"},
		&cli.StringFlag{Name: "retry-of"},
		&cli.StringSliceFlag{Name: "attr", Value: manyAttrArgs(300, 600)},
		&cli.BoolFlag{Name: "has-stats", Value: true},
	})

	_, err := startTestStep(t.Context(), stepCfg(srv.URL, project), cmd)
	require.NoError(t, err)

	require.Len(t, rec.itemStarts, 1)
	body := rec.itemStarts[0]
	assertCut(t, body["name"].(string), gorppkg.MaxItemNameLength)
	assert.Equal(t, testCaseID, body["testCaseId"], "a user-given ID is sent as given")
	assert.Len(t, body["attributes"], gorppkg.MaxAttributes)
}

// Not parallel: it captures the default logger.
func TestFinishSteps_LimitAttributes(t *testing.T) {
	logs := captureLogs(t)

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	attrs := manyAttrArgs(300, 600)

	var buf bytes.Buffer
	require.NoError(
		t,
		finishTestStep(t.Context(), stepCfg(srv.URL, project), stepCmd(&buf, []cli.Flag{
			&cli.StringFlag{Name: "launch-uuid", Value: "launch-uuid-1"},
			&cli.StringFlag{Name: "item-uuid", Value: "item-1"},
			&cli.StringFlag{Name: "status"},
			&cli.StringFlag{Name: "description"},
			&cli.StringFlag{Name: "issue-type"},
			&cli.StringSliceFlag{Name: "attr", Value: attrs},
		})),
	)
	require.NoError(
		t,
		finishLaunchStep(t.Context(), stepCfg(srv.URL, project), stepCmd(&buf, []cli.Flag{
			&cli.StringFlag{Name: "launch-uuid", Value: "launch-uuid-1"},
			&cli.StringFlag{Name: "status"},
			&cli.StringFlag{Name: "description"},
			&cli.StringSliceFlag{Name: "attr", Value: attrs},
		})),
	)

	for _, body := range []map[string]any{rec.itemFinishes[0], rec.launchFinish[0]} {
		raw := body["attributes"].([]any)
		assert.Len(t, raw, gorppkg.MaxAttributes)
		first := raw[0].(map[string]any)
		assert.Equal(t, gorppkg.MaxAttributeLength, utf16Units(first["value"].(string)))
	}
	assert.Equal(t, 2, strings.Count(logs.String(), "too many attributes"), logs.String())
}

// A testCaseId given with --test-case-id goes out as it is, short or long: the server shortens an
// over-long one itself.
func TestStartTestStep_UserTestCaseIDUnchanged(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"my-case", strings.Repeat("😀", 1500)} {
		srv, rec := newStartBodiesServer(t, "proj")
		var buf bytes.Buffer
		cmd := stepCmd(&buf, []cli.Flag{
			&cli.StringFlag{Name: "launch-uuid", Value: "launch-uuid-1"},
			&cli.StringFlag{Name: "name", Value: "n"},
			&cli.StringFlag{Name: "type", Value: "STEP"},
			&cli.StringFlag{Name: "parent-uuid"},
			&cli.StringFlag{Name: "description"},
			&cli.StringFlag{Name: "code-ref"},
			&cli.StringFlag{Name: "test-case-id", Value: id},
			&cli.StringSliceFlag{Name: "param"},
			&cli.StringFlag{Name: "retry-of"},
			&cli.StringSliceFlag{Name: "attr"},
			&cli.BoolFlag{Name: "has-stats", Value: true},
		})

		_, err := startTestStep(t.Context(), stepCfg(srv.URL, "proj"), cmd)
		require.NoError(t, err)

		require.Len(t, rec.itemStarts, 1)
		assert.Equal(t, id, rec.itemStarts[0]["testCaseId"])
	}
}

// logJSON is the "[{...}]" part of a multipart log request.
var logJSON = regexp.MustCompile(`(?s)\[\{.*\}\]`)

// Two tests whose names agree in more than the item name limit get the same cut name, but their IDs
// stay apart, and each one's finish and log reach its own item.
func TestReportLaunch_LongNamesWithCommonPrefix(t *testing.T) {
	t.Parallel()

	project := "proj"
	srv, rec := newStartBodiesServer(t, project)
	prefix := "TestLong_" + strings.Repeat("x", 1030)
	testA, testB := prefix+"A", prefix+"B"
	var lines []string
	for i, test := range []string{testA, testB} {
		lines = append(
			lines,
			fmt.Sprintf(
				`{"time":"2025-01-01T00:00:0%dZ","action":"run","package":"p","test":%q}`,
				2*i,
				test,
			),
			fmt.Sprintf(
				`{"time":"2025-01-01T00:00:0%dZ","action":"output","package":"p","test":%q,"output":"out-%d\n"}`,
				2*i,
				test,
				i,
			),
			fmt.Sprintf(
				`{"time":"2025-01-01T00:00:0%dZ","action":"pass","package":"p","test":%q}`,
				2*i+1,
				test,
			),
		)
	}
	lines = append(lines, `{"time":"2025-01-01T00:00:09Z","action":"pass","package":"p"}`)
	cfg := &clientConfig{URL: srv.URL, Project: project, ApiKey: "tok"}

	_, _, err := reportLaunch(t.Context(), cfg, reportCmd(writeEvents(t, lines), "launch", false))
	require.NoError(t, err)

	require.Len(t, rec.itemStarts, 3) // suite, A, B
	a, b := rec.itemStarts[1], rec.itemStarts[2]
	assert.Equal(t, a["name"], b["name"], "the cut names are equal")
	assertCut(t, a["name"].(string), gorppkg.MaxItemNameLength)
	assert.NotEqual(t, a["uniqueId"], b["uniqueId"])
	assert.NotEqual(t, a["testCaseId"], b["testCaseId"])
	assert.LessOrEqual(t, utf16Units(a["uniqueId"].(string)), gorppkg.MaxUniqueIDLength)

	// items: suite item-1, A item-2, B item-3; A and B are finished, then the suite
	assert.Equal(t, []string{
		"/api/v2/proj/item/item-2", "/api/v2/proj/item/item-3", "/api/v2/proj/item/item-1",
	}, rec.itemFinishURL)

	itemOf := map[string]string{}
	for _, body := range rec.logBodies {
		var logs []map[string]any
		require.NoError(t, json.Unmarshal([]byte(logJSON.FindString(body)), &logs))
		for _, l := range logs {
			itemOf[l["message"].(string)], _ = l["itemUuid"].(string)
		}
	}
	assert.Equal(t, map[string]string{"out-0\n": "item-2", "out-1\n": "item-3"}, itemOf)
}

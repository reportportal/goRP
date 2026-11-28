package rpagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// decodeLogRQs reads the logs of a POST .../log request: a single JSON log, or the
// multipart batch the agent sends per spec.
func decodeLogRQs(t *testing.T, r *http.Request) []openapi.SaveLogRQ {
	t.Helper()
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			t.Errorf("parse batch: %v", err)
			return nil
		}
		var batch []openapi.SaveLogRQ
		for _, v := range r.MultipartForm.Value["json_request_part"] {
			if err := json.Unmarshal([]byte(v), &batch); err != nil {
				t.Errorf("decode batch: %v", err)
			}
		}
		return batch
	}
	var one openapi.SaveLogRQ
	_ = json.NewDecoder(r.Body).Decode(&one)
	return []openapi.SaveLogRQ{one}
}

func newTestListener(t *testing.T, h http.HandlerFunc, opts ...gorp.Option) *TestListener {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tl := NewTestListener(
		NewReportingClient(srv.URL, "proj", "secret-key", false, opts...),
		"launch-1",
		"My Launch",
	)
	t.Cleanup(func() { _ = tl.Close(context.Background()) })
	return tl
}

// flush waits until the listener has sent what it queued: it reports in the background.
func flush(t *testing.T, tl *TestListener) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = tl.Flush(ctx)
}

// aliases names the items a fake server is asked to start "<prefix>1", "<prefix>2", ... in the
// order of their starts, the way the fakes numbered their own IDs before the client chose the
// UUIDs. The caller guards it.
type aliases struct {
	prefix string
	names  map[string]string
}

// add gives the UUID of a start the next name.
func (a *aliases) add(uuid string) string {
	if a.names == nil {
		a.names = map[string]string{}
	}
	name := fmt.Sprintf("%s%d", a.prefix, len(a.names)+1)
	a.names[uuid] = name
	return name
}

// of returns the name of a UUID, or the ID itself for an item the fake did not start.
func (a *aliases) of(id string) string {
	if name, ok := a.names[id]; ok {
		return name
	}
	return id
}

// echoID answers an item start the way ReportPortal does: with the UUID the client chose.
func echoID(w http.ResponseWriter, r *http.Request) {
	var rq struct{ UUID string }
	_ = json.NewDecoder(r.Body).Decode(&rq)
	writeJSON(w, `{"id":"`+rq.UUID+`"}`)
}

func TestStartTestSendsExpectedRequest(t *testing.T) {
	var gotPath, gotAuth string
	var got openapi.StartTestItemRQ
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = strings.TrimSuffix(r.URL.Path, "/"), r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, `{"id":"`+got.Uuid+`"}`)
	})

	prio := 0
	id := tl.Start(StartItem{
		Name:       "adds",
		Priority:   &prio,
		Parameters: []*Parameter{{Key: "a", Value: "1"}},
		Type:       gorp.TestItemTypes.Step,
		RefID:      "JIRA-1",
		Identity:   ItemIdentity{TestCaseID: "pkg > adds", CodeRef: "a_test.go:10"},
	})
	flush(t, tl)

	if id == "" || id != got.Uuid {
		t.Fatalf("id = %q, want the UUID of the request %q", id, got.Uuid)
	}
	if gotPath != "/api/v2/proj/item" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if got.LaunchUuid != "launch-1" || got.Name != "adds" || got.Type != "STEP" || got.Uuid == "" {
		t.Errorf("unexpected body: %+v", got)
	}
	attrs := map[string]string{}
	for _, a := range got.Attributes {
		attrs[*a.Key] = a.Value
	}
	if attrs["priority"] != "P0" || attrs["testReferenceId"] != "JIRA-1" {
		t.Errorf("attributes = %v", attrs)
	}
	if got.TestCaseId == nil || *got.TestCaseId != "pkg > adds" ||
		got.CodeRef == nil || *got.CodeRef != "a_test.go:10" ||
		got.UniqueId == nil || *got.UniqueId == "" {
		t.Errorf("identity fields = %+v", got)
	}
	if got.HasStats == nil || !*got.HasStats {
		t.Errorf("hasStats must default to true")
	}
	if len(got.Parameters) != 1 || got.Parameters[0].Key != "a" || *got.Parameters[0].Value != "1" {
		t.Errorf("parameters = %+v", got.Parameters)
	}
}

func TestStartTestUnderParentUsesChildEndpoint(t *testing.T) {
	var gotPath string
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		echoID(w, r)
	})
	if id := tl.Start(
		StartItem{Name: "child", ParentID: "parent-1", Type: gorp.TestItemTypes.Step},
	); id == "" {
		t.Fatal("no id")
	}
	flush(t, tl)
	if gotPath != "/api/v2/proj/item/parent-1" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestWorkerRetriesServerErrorWithSameUUID(t *testing.T) {
	var calls int32
	var uuids []string
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		var rq openapi.StartTestItemRQ
		_ = json.NewDecoder(r.Body).Decode(&rq)
		uuids = append(uuids, rq.Uuid)
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, `{"id":"`+rq.Uuid+`"}`)
	}, workerRetry)

	ctx := context.Background()
	id := tl.StartAndWait(ctx, StartItem{Name: "flaky", Type: gorp.TestItemTypes.Step})
	if id == "" {
		t.Fatal("the start was not retried")
	}
	if len(uuids) != 2 || uuids[0] != uuids[1] || uuids[0] != id {
		t.Errorf("retry must reuse the client UUID %s, got %v", id, uuids)
	}
}

func TestWorkerDoesNotRetryClientError(t *testing.T) {
	var calls int32
	tl := newTestListener(t, func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
	}, workerRetry)
	ctx := context.Background()
	if id := tl.StartAndWait(ctx, StartItem{Name: "bad", Type: gorp.TestItemTypes.Step}); id != "" {
		t.Fatalf("id = %q, want empty", id)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (4xx must not be retried)", calls)
	}
}

// A log batch is never sent again: ReportPortal has no key to drop a duplicate log by.
func TestWorkerNeverSendsALogTwice(t *testing.T) {
	var logRequests int32
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			_ = decodeLogRQs(t, r)
			atomic.AddInt32(&logRequests, 1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, `{}`)
	}, workerRetry)
	tl.QueueLog("item", gorp.LogLevelInfo, "once", time.Time{})
	flush(t, tl)
	if n := atomic.LoadInt32(&logRequests); n != 1 {
		t.Errorf("log requests = %d, want 1", n)
	}
}

func TestSendLogAndFinishTest(t *testing.T) {
	var logBody openapi.SaveLogRQ
	var finishBody openapi.FinishTestItemRQ
	var paths []string
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v2/proj/log":
			if logs := decodeLogRQs(t, r); len(logs) == 1 {
				logBody = logs[0]
			}
		case "PUT /api/v2/proj/item/item-1":
			_ = json.NewDecoder(r.Body).Decode(&finishBody)
		}
		writeJSON(w, `{}`)
	})

	logAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	endAt := logAt.Add(time.Second)
	tl.QueueLog("item-1", gorp.LogLevelInfo, "hello", logAt)
	tl.FinishTest("t", gorp.Statuses.Failed, "item-1", endAt)
	flush(t, tl)

	if !logBody.Time.Equal(logAt) {
		t.Errorf("log time = %v, want the emit time %v", logBody.Time, logAt)
	}
	if !finishBody.EndTime.Equal(endAt) {
		t.Errorf("end time = %v, want %v", finishBody.EndTime, endAt)
	}

	if *logBody.ItemUuid != "item-1" || *logBody.Message != "hello" || *logBody.Level != "INFO" ||
		logBody.LaunchUuid != "launch-1" {
		t.Errorf("log body = %+v", logBody)
	}
	if *finishBody.Status != "FAILED" || finishBody.LaunchUuid != "launch-1" {
		t.Errorf("finish body = %+v", finishBody)
	}
}

func TestMapGinkgoStateToStatus(t *testing.T) {
	cases := map[string]gorp.Status{
		"passed":      gorp.Statuses.Passed,
		"failed":      gorp.Statuses.Failed,
		"panicked":    gorp.Statuses.Failed,
		"interrupted": gorp.Statuses.Interrupted,
		"aborted":     gorp.Statuses.Interrupted,
		"timedout":    gorp.Statuses.Interrupted,
		"skipped":     gorp.Statuses.Skipped,
		"pending":     gorp.Statuses.Skipped,
		"unknown":     gorp.Statuses.Skipped,
	}
	for in, want := range cases {
		if got := MapGinkgoStateToStatus(in); got != want {
			t.Errorf("MapGinkgoStateToStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStartIdentityIsIndependentOfParentAndRun(t *testing.T) {
	var bodies []openapi.StartTestItemRQ
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		var rq openapi.StartTestItemRQ
		_ = json.NewDecoder(r.Body).Decode(&rq)
		bodies = append(bodies, rq)
		writeJSON(w, `{"id":"`+rq.Uuid+`"}`)
	})
	identity := ItemIdentity{TestCaseID: "pkg > Calc > adds", CodeRef: "calc_test.go:14"}

	// The same spec in two launches: different parent item IDs, same identity.
	tl.Start(
		StartItem{
			Name:     "adds",
			ParentID: "parent-run-1",
			Type:     gorp.TestItemTypes.Step,
			Identity: identity,
		},
	)
	tl.Start(
		StartItem{
			Name:     "adds",
			ParentID: "parent-run-2",
			Type:     gorp.TestItemTypes.Step,
			Identity: identity,
		},
	)
	flush(t, tl)

	if len(bodies) != 2 {
		t.Fatalf("got %d requests", len(bodies))
	}
	a, b := bodies[0], bodies[1]
	if *a.TestCaseId != *b.TestCaseId || *a.UniqueId != *b.UniqueId || *a.CodeRef != *b.CodeRef {
		t.Errorf("identity changed between runs: %+v vs %+v", a, b)
	}
	if a.Uuid == b.Uuid {
		t.Errorf("the item's own uuid must be unique per start")
	}
	if strings.Contains(*a.TestCaseId, "parent-run") {
		t.Errorf("testCaseId must not contain the parent ID: %s", *a.TestCaseId)
	}
}

func TestStartWithoutIdentityOmitsIdentityFields(t *testing.T) {
	var got openapi.StartTestItemRQ
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, `{"id":"x"}`)
	})
	tl.Start(StartItem{Name: "n", Type: gorp.TestItemTypes.Step, NoStats: true})
	flush(t, tl)
	if got.TestCaseId != nil || got.UniqueId != nil || got.CodeRef != nil {
		t.Errorf("identity fields must be omitted: %+v", got)
	}
	if got.HasStats == nil || *got.HasStats {
		t.Errorf("NoStats must send hasStats=false")
	}
}

func TestZeroTimesMeanNow(t *testing.T) {
	var start openapi.StartTestItemRQ
	var logBody openapi.SaveLogRQ
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			if logs := decodeLogRQs(t, r); len(logs) == 1 {
				logBody = logs[0]
			}
		} else {
			_ = json.NewDecoder(r.Body).Decode(&start)
		}
		writeJSON(w, `{"id":"x"}`)
	})
	before := time.Now().Add(-time.Second)
	tl.Start(StartItem{Name: "n", Type: gorp.TestItemTypes.Step})
	tl.QueueLog("x", gorp.LogLevelInfo, "m", time.Time{})
	flush(t, tl)
	if start.StartTime.Before(before) || logBody.Time.Before(before) {
		t.Errorf("zero times must default to now: start=%v log=%v", start.StartTime, logBody.Time)
	}
}

func TestStartUsesGivenStartTime(t *testing.T) {
	var got openapi.StartTestItemRQ
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, `{"id":"x"}`)
	})
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tl.Start(StartItem{Name: "n", Type: gorp.TestItemTypes.Step, StartTime: at})
	flush(t, tl)
	if !got.StartTime.Equal(at) {
		t.Errorf("start time = %v, want %v", got.StartTime, at)
	}
}

func TestStartRetryOfSendsRetryFlags(t *testing.T) {
	var got map[string]any
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, `{"id":"x"}`)
	})
	tl.Start(StartItem{Name: "s", Type: gorp.TestItemTypes.Step, RetryOf: "prev-id"})
	flush(t, tl)
	if got["retry"] != true || got["retryOf"] != "prev-id" {
		t.Errorf("retry fields = %v / %v, want true / prev-id", got["retry"], got["retryOf"])
	}
}

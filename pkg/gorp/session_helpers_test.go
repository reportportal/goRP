package gorp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeStart is an item start as fakeRP stored it.
type fakeStart struct {
	UUID   string
	Parent string // empty for a root item
	Name   string
	Body   map[string]any
}

// fakeFinish is an item finish as fakeRP received it.
type fakeFinish struct {
	UUID   string
	Status string
	Body   map[string]any
}

// fakeHook may answer a request itself; it returns true then. It runs without the lock of fakeRP.
type fakeHook func(w http.ResponseWriter, r *http.Request, body map[string]any) bool

// fakeRP is a ReportPortal fake for the reporting endpoints of project "prj". It checks the order of
// what it receives while serving, the way the server needs it:
//
//   - a child start arrives only after the start of its parent was answered;
//   - every item of a log batch has an answered start;
//   - the launch finish arrives when no item request or log batch is under way.
//
// A start with a UUID it has stored already is answered again, but stored once, like the server does.
type fakeRP struct {
	*httptest.Server

	mu             sync.Mutex
	launchStarts   []map[string]any
	launchFinishes []map[string]any
	starts         []fakeStart
	answered       map[string]bool
	finishes       []fakeFinish
	logs           []map[string]any
	logRequests    int
	// inflight are the item requests and log batches under way, see endingWriter
	inflight   map[*endingWriter]struct{}
	violations []string
	// known are UUIDs of items started elsewhere (Launch.Item) that children may name as parent
	known map[string]bool

	onLaunchStart  fakeHook
	onLaunchFinish fakeHook
	onStart        fakeHook
	onFinish       fakeHook
	onLog          fakeHook
}

func newFakeRP(t *testing.T) *fakeRP {
	t.Helper()
	f := &fakeRP{
		answered: map[string]bool{},
		known:    map[string]bool{},
		inflight: map[*endingWriter]struct{}{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/prj/launch", func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body == nil {
			return
		}
		f.mu.Lock()
		f.launchStarts = append(f.launchStarts, body)
		hook := f.onLaunchStart
		f.mu.Unlock()
		if hook != nil && hook(w, r, body) {
			return
		}
		id, _ := body["uuid"].(string)
		if id == "" {
			id = "rerun-launch-uuid"
		}
		writeJSON(w, http.StatusCreated, map[string]string{"id": id})
	})
	mux.HandleFunc(
		"PUT /api/v2/prj/launch/{id}/finish",
		func(w http.ResponseWriter, r *http.Request) {
			body := decodeBody(t, r)
			if body == nil {
				return
			}
			f.checkNothingUnderWay()
			f.mu.Lock()
			body["_launch"] = r.PathValue("id")
			f.launchFinishes = append(f.launchFinishes, body)
			hook := f.onLaunchFinish
			f.mu.Unlock()
			if hook != nil && hook(w, r, body) {
				return
			}
			writeJSON(
				w,
				http.StatusOK,
				map[string]string{"id": r.PathValue("id"), "link": "http://rp/ui/1"},
			)
		},
	)
	startItem := func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body == nil {
			return
		}
		id, _ := body["uuid"].(string)
		name, _ := body["name"].(string)
		parent := r.PathValue("parent")

		f.mu.Lock()
		if parent != "" && !f.answered[parent] && !f.known[parent] {
			f.violations = append(
				f.violations,
				fmt.Sprintf("start of %q before its parent %s was answered", name, parent),
			)
		}
		hook := f.onStart
		f.mu.Unlock()
		w = f.ending(w, r)
		defer w.(*endingWriter).end()

		if hook != nil && hook(w, r, body) {
			return
		}
		f.mu.Lock()
		if !f.answered[id] {
			f.starts = append(f.starts, fakeStart{UUID: id, Parent: parent, Name: name, Body: body})
		}
		f.answered[id] = true
		f.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]string{"id": id})
	}
	mux.HandleFunc("POST /api/v2/prj/item/", startItem)
	mux.HandleFunc("POST /api/v2/prj/item/{parent}", startItem)
	mux.HandleFunc("PUT /api/v2/prj/item/{id}", func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body == nil {
			return
		}
		f.mu.Lock()
		hook := f.onFinish
		f.mu.Unlock()
		w = f.ending(w, r)
		defer w.(*endingWriter).end()

		if hook != nil && hook(w, r, body) {
			return
		}
		status, _ := body["status"].(string)
		f.mu.Lock()
		f.finishes = append(
			f.finishes,
			fakeFinish{UUID: r.PathValue("id"), Status: status, Body: body},
		)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"message": "finished"})
	})
	mux.HandleFunc("POST /api/v2/prj/log", func(w http.ResponseWriter, r *http.Request) {
		// A client that gave up during the upload leaves a body that can't be parsed. Resty even ends
		// a canceled upload well-formed: its part reader stops at the cancel (gracefulStopReader), and
		// the closing boundary is still written, so the JSON part is cut short. The client doesn't wait
		// for the answer of such a request: nothing to check.
		var batch []map[string]any
		if r.ParseMultipartForm(32<<20) != nil ||
			json.Unmarshal([]byte(r.FormValue("json_request_part")), &batch) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// a server notices that the client went away only once the body is read
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.logRequests++
		for _, l := range batch {
			if item, ok := l["itemUuid"].(string); ok && !f.answered[item] && !f.known[item] {
				f.violations = append(
					f.violations,
					fmt.Sprintf(
						"log %q of item %s before its start was answered",
						l["message"],
						item,
					),
				)
			}
		}
		hook := f.onLog
		f.mu.Unlock()
		w = f.ending(w, r)
		defer w.(*endingWriter).end()

		if hook != nil && hook(w, r, nil) {
			return
		}
		responses := make([]map[string]string, 0, len(batch))
		for i, l := range batch {
			if msg, _ := l["message"].(string); strings.HasPrefix(msg, "bad") {
				responses = append(
					responses,
					map[string]string{"message": "rejected", "stackTrace": "rejected"},
				)
				continue
			}
			responses = append(responses, map[string]string{"id": fmt.Sprintf("log-%d", i)})
		}
		f.mu.Lock()
		f.logs = append(f.logs, batch...)
		f.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"responses": responses})
	})

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		assert.Empty(t, f.violations, "order violations")
	})
	return f
}

// endingWriter ends a request for the checks of fakeRP as soon as its answer is written: the client
// may send the next request right after it. A request that ends without an answer was given up by
// the client (its context is done), see checkNothingUnderWay.
type endingWriter struct {
	http.ResponseWriter
	f        *fakeRP
	once     sync.Once
	done     chan struct{}
	answered bool // set before done is closed
}

// ending registers a request as under way until its answer is written or the handler returns.
func (f *fakeRP) ending(w http.ResponseWriter, _ *http.Request) http.ResponseWriter {
	e := &endingWriter{ResponseWriter: w, f: f, done: make(chan struct{})}
	f.mu.Lock()
	f.inflight[e] = struct{}{}
	f.mu.Unlock()
	return e
}

// end is deferred by the handlers: a request that got no answer by then was abandoned by the client.
func (e *endingWriter) end() {
	e.finish(false)
}

func (e *endingWriter) finish(answered bool) {
	e.once.Do(func() {
		e.f.mu.Lock()
		delete(e.f.inflight, e)
		e.f.mu.Unlock()
		e.answered = answered
		close(e.done)
	})
}

func (e *endingWriter) WriteHeader(code int) {
	e.finish(true)
	e.ResponseWriter.WriteHeader(code)
}

func (e *endingWriter) Write(b []byte) (int, error) {
	e.finish(true)
	return e.ResponseWriter.Write(b)
}

func (e *endingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	e.finish(true)
	return http.NewResponseController(e.ResponseWriter).Hijack()
}

// checkNothingUnderWay records a violation when the launch finish arrives while the client still
// waits for an item request or a log batch. A request the client gave up on (canceled) may still be
// in its handler for a moment, until the server notices: it ends without an answer, which is fine.
func (f *fakeRP) checkNothingUnderWay() {
	f.mu.Lock()
	under := make([]*endingWriter, 0, len(f.inflight))
	for e := range f.inflight {
		under = append(under, e)
	}
	f.mu.Unlock()
	violated := 0
	for _, e := range under {
		select {
		case <-e.done:
			if e.answered {
				violated++
			}
		case <-time.After(time.Second):
			violated++
		}
	}
	if violated > 0 {
		f.mu.Lock()
		f.violations = append(
			f.violations,
			fmt.Sprintf("launch finish with %d requests under way", violated),
		)
		f.mu.Unlock()
	}
}

func (f *fakeRP) client(t *testing.T, opts ...Option) *ReportingClient {
	t.Helper()
	return NewReportingClient(f.URL, "prj", WithApiKeyAuth(t.Context(), "key"), opts...)
}

// set changes the fake under its lock.
func (f *fakeRP) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeRP) launchStarted() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.launchStarts...)
}

func (f *fakeRP) startedItems() []fakeStart {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeStart(nil), f.starts...)
}

func (f *fakeRP) finishedItems() []fakeFinish {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeFinish(nil), f.finishes...)
}

func (f *fakeRP) launchFinished() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.launchFinishes...)
}

func (f *fakeRP) savedLogs() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.logs...)
}

func (f *fakeRP) requests() (starts, finishes, logRequests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts), len(f.finishes), f.logRequests
}

// decodeBody reads the JSON body of a request; nil when the client went away before it was read, or
// when it is not JSON (an assertion fails then). Handlers don't run in the test goroutine: no require.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	body := map[string]any{}
	// read to the end: a server notices that the client went away only once the body is read
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil
	}
	if len(data) > 0 && !assert.NoError(t, json.Unmarshal(data, &body)) {
		return nil
	}
	return body
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// failWith answers with an HTTP status and a ReportPortal error body.
func failWith(status int) fakeHook {
	return func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		writeJSON(w, status, map[string]any{"errorCode": 5000, "message": http.StatusText(status)})
		return true
	}
}

// errorRecorder is an error handler that keeps what it gets.
type errorRecorder struct {
	mu   sync.Mutex
	errs []error
}

func (e *errorRecorder) handle(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errs = append(e.errs, err)
}

func (e *errorRecorder) all() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]error(nil), e.errs...)
}

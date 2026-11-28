package rpagent

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reportportal/goRP/v5/pkg/gorp"
)

// The flush of a hook waits for a request and its retries: a worker that is not the first exits
// right after its last spec, so a flush that gave up after one hung attempt left the queue unsent.
func TestFlushReportsWaitsForTheRetriesOfAHungRequest(t *testing.T) {
	defer func(d time.Duration) { httpTimeout = d }(httpTimeout)
	httpTimeout = 100 * time.Millisecond

	var mu sync.Mutex
	var stored []string
	var attempts atomic.Int32
	tl := newTestListener(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "/item") {
			writeJSON(w, `{}`)
			return
		}
		var rq struct{ Name, UUID string }
		_ = json.NewDecoder(r.Body).Decode(&rq)
		if attempts.Add(1) == 1 {
			// the first attempt hangs past the HTTP timeout; the retry is answered
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		mu.Lock()
		stored = append(stored, rq.Name)
		mu.Unlock()
		writeJSON(w, `{"id":"`+rq.UUID+`"}`)
	}, workerRetry)

	tl.Start(StartItem{Name: "last spec", Type: gorp.TestItemTypes.Step})
	flushReports(tl.Flush)

	mu.Lock()
	defer mu.Unlock()
	if len(stored) != 1 {
		t.Fatalf("after the flush the server has %v (%d attempts)", stored, attempts.Load())
	}
}

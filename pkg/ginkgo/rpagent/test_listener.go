package rpagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// orNow returns t, or the current time when t is the zero value.
func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

func boolPtr(b bool) *bool            { return &b }
func strPtr(s string) *string         { return &s }
func statusPtr(s gorp.Status) *string { return strPtr(string(s)) }

// setParameters fills the request's parameters from the agent's.
//
// It goes through JSON on purpose, so the generated type of a parameter is never named: it was
// renamed between the released goRP and its master, and the agent has to build against both.
func setParameters(rq *openapi.StartTestItemRQ, params []*Parameter) {
	if len(params) == 0 {
		return
	}
	type parameter struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	list := make([]parameter, 0, len(params))
	for _, p := range params {
		list = append(list, parameter{Key: p.Key, Value: p.Value})
	}
	data, err := json.Marshal(list)
	if err == nil {
		err = json.Unmarshal(data, &rq.Parameters)
	}
	if err != nil {
		log.Printf("WARNING: could not set the parameters of %q: %v", rq.Name, err)
	}
}

// setNotIssue marks the request's item NOT_ISSUE. Through JSON for the same reason as
// setParameters: the generated Issue type was renamed too.
func setNotIssue(rq *openapi.FinishTestItemRQ) {
	if err := json.Unmarshal([]byte(`{"issueType":"`+notIssueType+`"}`), &rq.Issue); err != nil {
		log.Printf("WARNING: could not mark an item NOT_ISSUE: %v", err)
	}
}

// TestListener builds the requests of a worker and reports them through a gorp.Session that is
// attached to the launch of the wrapper. The session sends them in order, in the background; its
// errors are logged as warnings and never fail a spec.
type TestListener struct {
	session *gorp.Session
	launch  *gorp.Launch // nil when the session could not attach: the listener does nothing

	mu sync.Mutex
	// items are the items this process started and has not finished yet, by UUID. Any other UUID
	// (a suite of the wrapper, a container another worker created) is reported to as a handle.
	items map[string]*gorp.Item
	// pending are the UUIDs of shared items whose start outlived its wait, by key, see StartShared
	pending map[string]string
}

// NewTestListener attaches a reporting session to the launch launchUuid, which the wrapper owns:
// the listener never finishes it. No request is sent. Close the listener when the suite is done.
func NewTestListener(client *gorp.ReportingClient, launchUuid, launchName string) *TestListener {
	tl := &TestListener{
		session: gorp.NewSession(client, gorp.WithErrorHandler(func(err error) {
			log.Printf("WARNING: ReportPortal: %v", err)
		})),
		items:   map[string]*gorp.Item{},
		pending: map[string]string{},
	}
	l, err := tl.session.AttachLaunch(launchUuid)
	if err != nil {
		log.Printf("WARNING: nothing is reported to launch %q: %v", launchName, err)
		return tl
	}
	tl.launch = l
	return tl
}

// item returns the item with the UUID id: the one this process started, or a handle.
func (tl *TestListener) item(id string) *gorp.Item {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if it, ok := tl.items[id]; ok {
		return it
	}
	return tl.launch.Item(id)
}

// Flush waits until everything reported so far was sent, or ctx is done. It returns the errors
// not returned yet; they were logged already.
func (tl *TestListener) Flush(ctx context.Context) error {
	return tl.session.Flush(ctx)
}

// Close sends what is left and stops the session, see gorp.Session.Close.
func (tl *TestListener) Close(ctx context.Context) error {
	return tl.session.Close(ctx)
}

// StartItem describes a test item to start in ReportPortal.
type StartItem struct {
	Name       string
	ParentID   string // empty for a top-level item
	Priority   *int
	Parameters []*Parameter
	Type       gorp.TestItemType
	RefID      string // external test reference, sent as an attribute
	// Labels are Ginkgo labels, sent as bare-tag attributes (rp.* control labels excluded).
	Labels []string
	// NoStats excludes the item from launch statistics. Set it for By() child steps.
	NoStats bool
	// StartTime is when the item actually started. Zero means now.
	StartTime time.Time
	// Identity holds the run-independent testCaseId, codeRef and uniqueId source.
	Identity ItemIdentity
	// RetryOf is the ID of the previous attempt of the same spec. Setting it makes this
	// item a ReportPortal retry: the earlier attempts are folded under the last one and
	// only the last counts in the launch statistics.
	RetryOf string
}

// Start queues the start of a test item and returns its UUID at once, or "" when the listener
// reports nothing. Items started under it are sent after it; if its start fails, they are not
// sent at all (the session logs why).
func (tl *TestListener) Start(item StartItem) string {
	if tl.launch == nil {
		return ""
	}
	rq := &openapi.StartTestItemRQ{
		Name:      item.Name,
		StartTime: orNow(item.StartTime),
		HasStats:  boolPtr(!item.NoStats),
		Type:      string(item.Type),
	}
	setParameters(rq, item.Parameters)
	if item.RetryOf != "" {
		rq.Retry = boolPtr(true)
		rq.RetryOf = strPtr(item.RetryOf)
	}
	if item.Identity.TestCaseID != "" {
		// ReportPortal would cut a longer one itself, and two long IDs could then collide.
		rq.TestCaseId = strPtr(gorp.BoundedID(item.Identity.TestCaseID, gorp.MaxTestCaseIDLength))
		rq.UniqueId = strPtr(item.Identity.uniqueID())
	}
	if item.Identity.CodeRef != "" {
		rq.CodeRef = strPtr(item.Identity.CodeRef)
	}

	if item.Priority != nil {
		// RP UI reads priority from attributes.
		rq.Attributes = append(rq.Attributes, openapi.ItemAttributesRQ{
			Key:   strPtr("priority"),
			Value: fmt.Sprintf("P%d", *item.Priority),
		})
	}

	if item.RefID != "" {
		// RP UI reads testReferenceId from attributes.
		rq.Attributes = append(rq.Attributes, openapi.ItemAttributesRQ{
			Key:   strPtr("testReferenceId"),
			Value: item.RefID,
		})
	}

	for _, l := range item.Labels {
		rq.Attributes = append(rq.Attributes, openapi.ItemAttributesRQ{Value: l})
	}

	var parent *gorp.Item
	if item.ParentID != "" {
		parent = tl.item(item.ParentID)
	}
	it := tl.launch.StartItem(parent, rq)
	tl.mu.Lock()
	tl.items[it.UUID()] = it
	tl.mu.Unlock()
	return it.UUID()
}

// StartAndWait is Start that waits until ReportPortal answered the start, or ctx is done. It
// returns "" when the item was not started. Use it before the UUID is given to other processes.
func (tl *TestListener) StartAndWait(ctx context.Context, item StartItem) string {
	id := tl.Start(item)
	if id == "" {
		return ""
	}
	if err := tl.item(id).Wait(ctx); err != nil {
		log.Printf("WARNING: %q was not started in ReportPortal: %v", item.Name, err)
		return ""
	}
	return id
}

// StartShared starts an item that other processes report under (a container), for the cache key
// key, and waits at most wait for ReportPortal to answer its start. It returns the UUID once the start
// was answered, and "" when the item was not started.
//
// When the wait ends first, the start is still under way (retries, a queue behind a slow request).
// StartShared then returns "" too, so the UUID is not given to other processes before the server
// has the item, but it keeps the item as pending under key: PendingShared returns it, so that this
// process reports under it, and the next StartShared for key waits for that item again instead of
// starting a second one.
func (tl *TestListener) StartShared(key string, wait time.Duration, item StartItem) string {
	tl.mu.Lock()
	id := tl.pending[key]
	tl.mu.Unlock()
	if id == "" {
		if id = tl.Start(item); id == "" {
			return ""
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	err := tl.item(id).Wait(ctx)
	tl.mu.Lock()
	defer tl.mu.Unlock()
	switch {
	case err == nil:
		delete(tl.pending, key)
		return id
	case err == ctx.Err(): //nolint:errorlint // Wait returns ctx.Err() itself when the wait ended first
		tl.pending[key] = id
		log.Printf("WARNING: %q is still being started in ReportPortal after %s; "+
			"only this process reports under it for now", item.Name, wait)
		return ""
	default:
		delete(tl.pending, key)
		log.Printf("WARNING: %q was not started in ReportPortal: %v", item.Name, err)
		return ""
	}
}

// PendingShared returns the UUID of the item StartShared keeps as pending under key, or "".
func (tl *TestListener) PendingShared(key string) string {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return tl.pending[key]
}

// notIssueType is the issue type that tells ReportPortal a skipped or failed item is not a
// defect, so it is not filed under To Investigate.
const notIssueType = "NOT_ISSUE"

// FinishTest finishes a test item. end is when the item actually finished; zero means now.
func (tl *TestListener) FinishTest(name string, status gorp.Status, id string, end time.Time) {
	tl.finishItem(name, status, id, end, false)
}

// FinishTestNotIssue is FinishTest that also marks the item NOT_ISSUE. Without that,
// ReportPortal files every skipped item under To Investigate.
func (tl *TestListener) FinishTestNotIssue(
	name string,
	status gorp.Status,
	id string,
	end time.Time,
) {
	tl.finishItem(name, status, id, end, true)
}

func (tl *TestListener) finishItem(
	name string,
	status gorp.Status,
	id string,
	end time.Time,
	notIssue bool,
) {
	if id == "" || tl.launch == nil {
		log.Printf("no test ID for %q, skipping finish", name)
		return
	}
	rq := &openapi.FinishTestItemRQ{
		EndTime: orNow(end),
		Status:  statusPtr(status),
	}
	if notIssue {
		setNotIssue(rq)
	}
	it := tl.item(id)
	tl.mu.Lock()
	delete(tl.items, id)
	tl.mu.Unlock()
	it.Finish(rq)
}

// QueueLog queues a log of the item itemID. at is when the entry was really emitted; zero means
// now. It is sent after the start of the item was answered.
func (tl *TestListener) QueueLog(itemID, level, message string, at time.Time) {
	if itemID == "" || tl.launch == nil {
		return
	}
	tl.item(itemID).Log(&openapi.SaveLogRQ{
		Level:   strPtr(level),
		Time:    orNow(at),
		Message: strPtr(message),
	})
}

// SendAttachmentLog queues a file, a temp copy the agent made, as a log attachment of the item
// itemID. The file is opened again when the session sends it, and removed then; if the log is
// never sent (its item was not started, ReportPortal stopped answering), it stays closed.
func (tl *TestListener) SendAttachmentLog(
	itemID, level, message, filePath, originalFilename string,
	at time.Time,
) {
	if itemID == "" || tl.launch == nil {
		return
	}
	at = orNow(at)
	file, err := os.Open(filePath)
	if err != nil {
		errMsg := fmt.Sprintf(
			"failed to open attachment %s: %v — original message: %s",
			originalFilename,
			err,
			message,
		)
		log.Printf("ERROR: %s", errMsg)
		tl.QueueLog(itemID, gorp.LogLevelError, errMsg, at)
		return
	}
	fileInfo, err := file.Stat()
	// Detect content type from first 512 bytes without loading the whole file.
	buf := make([]byte, 512)
	n, _ := file.Read(buf)
	_ = file.Close()
	if err != nil {
		tl.QueueLog(
			itemID,
			gorp.LogLevelError,
			fmt.Sprintf("failed to stat attachment %s: %v", originalFilename, err),
			at,
		)
		return
	}
	contentType := http.DetectContentType(buf[:n])

	LogVerboseOperation(
		fmt.Sprintf(
			"sending attachment: %s (%s, %d bytes)",
			originalFilename,
			contentType,
			fileInfo.Size(),
		),
	)

	tl.item(itemID).Log(
		&openapi.SaveLogRQ{
			Level:   strPtr(level),
			Time:    at,
			Message: strPtr(message),
			File:    &openapi.File{Name: strPtr(originalFilename)},
		},
		&gorp.ReaderMultipart{
			FileName:    originalFilename,
			ContentType: contentType,
			Reader:      &stagedFile{path: filePath},
		},
	)
}

// stagedFile reads a staged attachment: it opens the file at the first Read, when the session
// sends the log, and closes and removes it at the end (or at an error). The session reads an
// attachment once and never sends a log again. A log that is dropped never opens its file.
type stagedFile struct {
	path string
	file *os.File
	done bool
}

func (f *stagedFile) Read(p []byte) (int, error) {
	if f.done {
		return 0, io.EOF
	}
	if f.file == nil {
		file, err := os.Open(f.path)
		if err != nil {
			f.done = true
			return 0, err
		}
		f.file = file
	}
	n, err := f.file.Read(p)
	if err != nil {
		_ = f.file.Close()
		_ = os.Remove(f.path)
		f.file, f.done = nil, true
	}
	return n, err
}

// MapGinkgoStateToStatus converts a Ginkgo spec state string to a ReportPortal Status.
// All five Ginkgo failure states map to Failed or Interrupted:
//
//	failed, panicked → Failed
//	interrupted, aborted, timedout → Interrupted (test was running, not a logic failure)
func MapGinkgoStateToStatus(state string) gorp.Status {
	switch strings.ToLower(state) {
	case "passed":
		return gorp.Statuses.Passed
	case "failed", "panicked":
		return gorp.Statuses.Failed
	case "interrupted", "aborted", "timedout":
		return gorp.Statuses.Interrupted
	case "skipped", "pending":
		return gorp.Statuses.Skipped
	default:
		return gorp.Statuses.Skipped
	}
}

package gorp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// Defaults of LogBatcherOptions.
const (
	// DefaultLogBatchEntries is the number of logs sent in one request.
	DefaultLogBatchEntries = 10
	// DefaultLogBatchBytes limits the size of one request, far below the 128 MB a server accepts.
	DefaultLogBatchBytes = 16 << 20
	// DefaultLogBatchAttachments is the number of attachments in one request. A multipart request to
	// ReportPortal may have 50 parts (the default of the server's Tomcat, server.tomcat.max-part-count);
	// one of them is the JSON part with the logs. A request with 50 attachments is answered with a 500.
	DefaultLogBatchAttachments = 49
	// DefaultLogFlushInterval is how long a log waits for its batch to fill up before it is sent anyway.
	DefaultLogFlushInterval = 5 * time.Second
	// DefaultLogBatchesInFlight is the number of batch requests sent at the same time.
	DefaultLogBatchesInFlight = 4
)

// ErrLogBatcherClosed is returned by LogBatcher.Add after Close.
var ErrLogBatcherClosed = errors.New("log batcher is closed")

// LogBatchEntry is the server's answer for one log of a batch, in the order the logs were sent.
//
// A batch request is answered with 201 even when the server did not accept some of its logs: such an
// entry has no ID, and Message and StackTrace say why.
type LogBatchEntry struct {
	// ID is the UUID of the created log; empty when the log was not accepted
	ID string `json:"id,omitempty"`
	// Message and StackTrace describe the failure. ReportPortal up to at least 6.0 fills them the
	// other way round: Message has the stack trace and StackTrace the one-line message. Use Reason.
	Message    string `json:"message,omitempty"`
	StackTrace string `json:"stackTrace,omitempty"`
}

// Failed reports whether the server did not accept the log.
func (e LogBatchEntry) Failed() bool {
	return e.ID == ""
}

// Reason is the one-line description of the failure; empty when the log was accepted.
func (e LogBatchEntry) Reason() string {
	if !e.Failed() {
		return ""
	}
	// whichever field holds the short message: see LogBatchEntry.Message
	reason := e.StackTrace
	if reason == "" || (e.Message != "" && len(e.Message) < len(reason)) {
		reason = e.Message
	}
	reason, _, _ = strings.Cut(strings.TrimSpace(reason), "\n")
	if reason == "" {
		return "no log ID in the response"
	}
	return reason
}

// LogBatchError reports the logs of a batch which the server answered, but did not accept.
type LogBatchError struct {
	// Failed are the answers for the logs that were not accepted
	Failed []LogBatchEntry
	// Total is the number of logs in the batch
	Total int
}

func (e *LogBatchError) Error() string {
	reason := ""
	if len(e.Failed) > 0 {
		reason = ": " + e.Failed[0].Reason()
	}
	return fmt.Sprintf("%d of %d logs were not saved%s", len(e.Failed), e.Total, reason)
}

// LogBatcherOptions configure a LogBatcher. The zero value of a field selects its default.
type LogBatcherOptions struct {
	// MaxEntries is the number of logs that makes a batch complete (DefaultLogBatchEntries)
	MaxEntries int
	// MaxBytes is the size of the logs and their attachments that makes a batch complete
	// (DefaultLogBatchBytes). The size of an attachment is known only for a FileMultipart.
	MaxBytes int
	// MaxAttachments is the number of attachments one batch may have (DefaultLogBatchAttachments).
	// Raise it only if the server's limit of multipart parts was raised.
	MaxAttachments int
	// FlushInterval is how often an incomplete batch is sent (DefaultLogFlushInterval), so that the
	// logs of a long-running test show up while it runs. A negative value disables the timer.
	FlushInterval time.Duration
	// MaxInFlight is the number of requests sent at the same time (DefaultLogBatchesInFlight).
	// Add blocks while that many are under way.
	MaxInFlight int
	// OnBatch, if set, is called once for every batch when its request has ended, from the goroutine
	// of the request: logs is the number of logs in the batch, err is nil, the error of the request,
	// or a *LogBatchError for logs the server did not accept. It must not block and must not call
	// Sync or Close. Errors are still returned by Close as well.
	OnBatch func(logs int, err error)
}

func (o LogBatcherOptions) withDefaults() LogBatcherOptions {
	if o.MaxEntries <= 0 {
		o.MaxEntries = DefaultLogBatchEntries
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultLogBatchBytes
	}
	if o.MaxAttachments <= 0 {
		o.MaxAttachments = DefaultLogBatchAttachments
	}
	if o.FlushInterval == 0 {
		o.FlushInterval = DefaultLogFlushInterval
	}
	if o.MaxInFlight <= 0 {
		o.MaxInFlight = DefaultLogBatchesInFlight
	}
	return o
}

// LogBatcher collects logs and sends them to ReportPortal in batches. A batch is sent when it has
// MaxEntries logs, when the next log would take it over MaxBytes or MaxAttachments or has the file
// name of a log in it, when FlushInterval has passed, and on Flush and Close.
//
// Requests are sent in the background, up to MaxInFlight at a time; their errors, including logs the
// server answered but did not accept (LogBatchError), are returned by Close and passed to
// LogBatcherOptions.OnBatch as they happen. Sync waits for the requests without closing. A failed batch is not
// sent again: ReportPortal has no key to recognize a log it has seen already, so a repeated batch
// could store its logs twice.
//
// The attachments of a batch are loaded (Multipart.Load) right before its request. A log whose
// attachment can't be loaded is left out and reported in the LogBatchError of the batch; the other
// logs are sent. An answer that rejects the whole request (a 4xx or 5xx, e.g. an upload over the
// server's size limit) loses all logs of the batch.
//
// Add and Flush may be called from several goroutines. Close must not run concurrently with Add.
type LogBatcher struct {
	ctx    context.Context //nolint:containedctx // the context of the requests sent in the background
	client *ReportingClient
	opts   LogBatcherOptions

	// slots limits the requests under way to MaxInFlight
	slots chan struct{}
	// begin and observe, if set, are told about every request: begin when it starts, observe with
	// what begin returned when it ended. The session uses them for its breaker, which needs to know
	// what happened while a request was under way (see breaker.record).
	begin   func() uint64
	observe func(token uint64, logs int, err error)
	// detached is closed by detach: from then on no caller waits for a slot, see send
	detached   chan struct{}
	detachOnce sync.Once

	mu    sync.Mutex
	logs  []*openapi.SaveLogRQ
	files []Multipart
	// owners are the indexes in logs of the logs the files belong to
	owners []int
	bytes  int
	// fileNames are the File.Name of the logs of the current batch, see Add
	fileNames map[string]struct{}
	// taken numbers the batches; unfinished are the numbers of the batches whose request has not
	// ended yet, from the moment they are taken, and finished is closed and replaced when one ends
	taken       uint64
	unfinished  map[uint64]struct{}
	finished    chan struct{}
	closed      bool
	requests    errgroup.Group
	stop        chan struct{}
	stopped     chan struct{}
	closeOnce   sync.Once
	closeResult error
}

// NewLogBatcher creates a LogBatcher that sends its batches with client. The requests use ctx, so
// canceling it fails the batches that are not sent yet. Close must be called to send the last batch
// and to stop the flush timer.
func NewLogBatcher(
	ctx context.Context,
	client *ReportingClient,
	opts LogBatcherOptions,
) *LogBatcher {
	b := &LogBatcher{
		ctx:        ctx,
		client:     client,
		opts:       opts.withDefaults(),
		unfinished: map[uint64]struct{}{},
		finished:   make(chan struct{}),
		stop:       make(chan struct{}),
		stopped:    make(chan struct{}),
		detached:   make(chan struct{}),
	}
	b.slots = make(chan struct{}, b.opts.MaxInFlight)
	if b.opts.FlushInterval > 0 {
		go b.flushPeriodically()
	} else {
		close(b.stopped)
	}
	return b
}

// flushPeriodically sends incomplete batches every FlushInterval until Close.
func (b *LogBatcher) flushPeriodically() {
	defer close(b.stopped)
	ticker := time.NewTicker(b.opts.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.Flush()
		}
	}
}

// Add puts a log and its attachments into the current batch and sends the batch if it is complete.
// The name of an attachment must be the File.Name of the log, see ReportingClient.SaveLogBatch. Logs
// with the same file name never share a request: ReportPortal hands the parts of one name to the
// logs in order, and a log it rejects before it takes its part (an invalid level, say) would give
// its file to the next log of that name.
// The batcher owns the log from here on: it must not be changed after Add.
//
// Add blocks while MaxInFlight requests are under way. It returns ErrLogBatcherClosed after Close;
// errors of the requests are returned by Close.
func (b *LogBatcher) Add(log *openapi.SaveLogRQ, files ...Multipart) error {
	size := logSize(log, files)
	fileName := ""
	if log != nil && log.File != nil {
		fileName = log.File.GetName()
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrLogBatcherClosed
	}
	// the log does not fit into the current batch: send that first
	var before, after *logBatch
	_, repeated := b.fileNames[fileName]
	if len(b.logs) > 0 &&
		(b.bytes+size > b.opts.MaxBytes || len(b.files)+len(files) > b.opts.MaxAttachments || repeated) {
		before = b.take()
	}
	if fileName != "" {
		if b.fileNames == nil {
			b.fileNames = map[string]struct{}{}
		}
		b.fileNames[fileName] = struct{}{}
	}
	for range files {
		b.owners = append(b.owners, len(b.logs))
	}
	b.logs = append(b.logs, log)
	b.files = append(b.files, files...)
	b.bytes += size
	if len(b.logs) >= b.opts.MaxEntries {
		after = b.take()
	}
	b.mu.Unlock()

	// outside of the lock: sending blocks while MaxInFlight requests are under way
	b.send(before)
	b.send(after)
	return nil
}

// Sync sends the current batch, however small it is, and waits until the requests of all batches
// taken so far have ended, or ctx is done. Unlike Close, the batcher stays usable. It does not block
// on MaxInFlight: when no request slot is free, the batch waits for one in the background.
//
// The error is ctx's error when ctx ended first; errors of the requests are returned by Close (and
// passed to OnBatch).
func (b *LogBatcher) Sync(ctx context.Context) error {
	b.mu.Lock()
	if batch := b.take(); batch != nil {
		// started under the lock, so that Close, which sets closed under it, waits for the request
		// the request waits for its slot in the background, so that ctx bounds only the wait below
		b.requests.Go(func() error {
			if !b.acquire(b.ctx) {
				return b.runWithoutSlot(batch)
			}
			return b.run(batch)
		})
	}
	target := b.taken
	b.mu.Unlock()

	for {
		b.mu.Lock()
		pending := false
		for n := range b.unfinished {
			if n <= target {
				pending = true
				break
			}
		}
		finished := b.finished
		b.mu.Unlock()
		if !pending {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-finished:
		}
	}
}

// Flush sends the current batch, however small it is. It does not wait for the request.
func (b *LogBatcher) Flush() {
	b.mu.Lock()
	batch := b.take()
	b.mu.Unlock()

	b.send(batch)
}

// Close sends the last batch, waits for all requests and returns their errors: the first failed
// request, or a LogBatchError for logs the server did not accept. Further calls return the same.
func (b *LogBatcher) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()

		// the timer must not start a request while the requests are waited for
		close(b.stop)
		<-b.stopped

		b.Flush()
		b.closeResult = b.requests.Wait()
	})
	return b.closeResult
}

// logBatch is the content of one request.
type logBatch struct {
	n      uint64
	logs   []*openapi.SaveLogRQ
	files  []Multipart
	owners []int
}

// take empties the current batch and returns it, or nil if there is nothing to send. The caller
// holds b.mu. From here on the batch counts as unfinished for Sync.
func (b *LogBatcher) take() *logBatch {
	if len(b.logs) == 0 {
		return nil
	}
	b.taken++
	batch := &logBatch{n: b.taken, logs: b.logs, files: b.files, owners: b.owners}
	b.unfinished[batch.n] = struct{}{}
	b.logs, b.files, b.owners, b.bytes, b.fileNames = nil, nil, nil, 0, nil
	return batch
}

// acquire takes a request slot and reports whether it got one before ctx was done.
func (b *LogBatcher) acquire(ctx context.Context) bool {
	select {
	case b.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// send starts the request of a batch; it blocks while MaxInFlight requests are under way. Once the
// batcher's context is done the request is started without a slot: it fails at once. After detach it
// doesn't block: the batch waits for its slot in the background, like the one of Sync.
func (b *LogBatcher) send(batch *logBatch) {
	if batch == nil {
		return
	}
	select {
	case b.slots <- struct{}{}:
		b.requests.Go(func() error { return b.run(batch) })
		return
	case <-b.ctx.Done():
		b.requests.Go(func() error { return b.runWithoutSlot(batch) })
		return
	case <-b.detached:
	}
	b.requests.Go(func() error {
		if !b.acquire(b.ctx) {
			return b.runWithoutSlot(batch)
		}
		return b.run(batch)
	})
}

// detach releases the callers that wait for a slot and keeps later ones from waiting, see send. The
// session uses it in Launch.Abort, which must not wait behind log requests that hang.
func (b *LogBatcher) detach() {
	b.detachOnce.Do(func() { close(b.detached) })
}

// run sends a batch with a slot already taken and gives the slot back.
func (b *LogBatcher) run(batch *logBatch) error {
	defer func() { <-b.slots }()
	return b.runWithoutSlot(batch)
}

// runWithoutSlot sends a batch, reports the result and marks the batch finished.
func (b *LogBatcher) runWithoutSlot(batch *logBatch) error {
	var token uint64
	if b.begin != nil {
		token = b.begin()
	}
	err := b.request(batch)
	if b.observe != nil {
		b.observe(token, len(batch.logs), err)
	}
	if b.opts.OnBatch != nil {
		b.opts.OnBatch(len(batch.logs), err)
	}

	b.mu.Lock()
	delete(b.unfinished, batch.n)
	close(b.finished)
	b.finished = make(chan struct{})
	b.mu.Unlock()

	return err
}

func (b *LogBatcher) request(batch *logBatch) error {
	logs, files, unreadable := batch.load()
	if len(logs) == 0 {
		// not an answer of the server, so no LogBatchError
		return fmt.Errorf(
			"sending a batch of %d logs: no log is left: %w",
			len(batch.logs),
			errors.Join(unreadable...),
		)
	}
	entries, err := b.client.SaveLogBatch(b.ctx, logs, files)
	if err != nil {
		err = fmt.Errorf("sending a batch of %d logs: %w", len(logs), err)
		if len(unreadable) > 0 {
			err = fmt.Errorf(
				"%w; %d more logs were not sent: %w",
				err,
				len(unreadable),
				unreadable[0],
			)
		}
		return err
	}
	failed := make([]LogBatchEntry, 0, len(unreadable))
	for _, err := range unreadable {
		failed = append(failed, LogBatchEntry{Message: err.Error()})
	}
	var batchErr *LogBatchError
	if errors.As(checkLogBatch(entries, len(logs)), &batchErr) {
		failed = append(failed, batchErr.Failed...)
	}
	if len(failed) == 0 {
		return nil
	}
	return &LogBatchError{Failed: failed, Total: len(batch.logs)}
}

// loadedMultipart is an attachment Load was called for already. It hands out the reader of that call
// itself, so that the request can still close it (an *os.File, say) or seek in it.
type loadedMultipart struct {
	name, contentType string
	reader            io.Reader
}

//nolint:nonamedreturns // as Multipart
func (m *loadedMultipart) Load() (fileName, contentType string, reader io.Reader, err error) {
	return m.name, m.contentType, m.reader, nil
}

// load loads the attachments of a batch before the request, so that one that can't be loaded loses
// its own log only, not the batch. It returns the logs and the loaded attachments to send, and an error
// for every log that is left out.
func (batch *logBatch) load() ([]*openapi.SaveLogRQ, []Multipart, []error) {
	loaded := make([]Multipart, len(batch.files))
	bad := map[int]error{}
	for i, file := range batch.files {
		owner := batch.owners[i]
		if _, ok := bad[owner]; ok {
			continue
		}
		name, contentType, reader, err := file.Load()
		if err == nil && name == "" {
			err = errMultipartFilename
		}
		if err != nil {
			bad[owner] = err
			continue
		}
		loaded[i] = &loadedMultipart{name: name, contentType: contentType, reader: reader}
	}
	if len(bad) == 0 {
		return batch.logs, loaded, nil
	}

	logs := make([]*openapi.SaveLogRQ, 0, len(batch.logs)-len(bad))
	unreadable := make([]error, 0, len(bad))
	for i, log := range batch.logs {
		if err, ok := bad[i]; ok {
			unreadable = append(
				unreadable,
				fmt.Errorf("attachment of log %q can't be read: %w", log.GetMessage(), err),
			)
			continue
		}
		logs = append(logs, log)
	}
	files := make([]Multipart, 0, len(loaded))
	for i, file := range loaded {
		if _, ok := bad[batch.owners[i]]; !ok {
			files = append(files, file)
		}
	}
	return logs, files, unreadable
}

// checkLogBatch turns the answer for a batch into an error if a log was not accepted. Only entries
// that are there and have no ID count: a response with fewer entries than the batch is not judged.
func checkLogBatch(entries []LogBatchEntry, total int) error {
	var failed []LogBatchEntry
	for _, entry := range entries {
		if entry.Failed() {
			failed = append(failed, entry)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return &LogBatchError{Failed: failed, Total: total}
}

// logSize estimates what a log adds to the size of a request: its JSON and its attachments, as far
// as their size is known without reading them.
func logSize(log *openapi.SaveLogRQ, files []Multipart) int {
	size := 0
	if encoded, err := json.Marshal(log); err == nil {
		size = len(encoded)
	}
	for _, file := range files {
		if fm, ok := file.(*FileMultipart); ok && fm.File != nil {
			if info, err := os.Stat(fm.Name()); err == nil {
				size += int(info.Size())
			}
		}
	}
	return size
}

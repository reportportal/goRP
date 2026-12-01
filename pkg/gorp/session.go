package gorp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// Errors of a Session, for use with [errors.Is].
var (
	// ErrLaunchNotFinished: the launch was not finished and may be left In Progress. Launch.Finish and
	// Launch.Abort return it; after Launch.Finish the owner of the launch calls Launch.Abort.
	ErrLaunchNotFinished = errors.New("launch not finished, it may be left in progress")
	// ErrBreakerOpen: too many requests in a row failed because ReportPortal did not answer (or
	// answered with a 5xx), so the session stopped reporting, see WithBreakerThreshold.
	ErrBreakerOpen = errors.New("ReportPortal is not responding, reporting stopped")
	// ErrSessionClosed: the call came after Session.Close (or Launch.Finish, Launch.Abort, Launch.AbortItems).
	ErrSessionClosed = errors.New("session is closed")
	// ErrLaunchAttached: Launch.Finish of a launch the session did not start. It is finished by its owner.
	ErrLaunchAttached = errors.New("launch is attached, it is finished by its owner")
	// ErrNotStarted: the start of the item, or of one of its parents, failed. What was reported for
	// the item is not sent: the server would accept it and drop it later.
	ErrNotStarted = errors.New("item was not started")
)

// sessionKeptErrors is the number of errors a session keeps between two calls that return them;
// the rest is only counted, so that a dead server doesn't grow the memory.
const sessionKeptErrors = 32

// defaultAbortLogWait is how long Launch.Abort waits for the log requests under way and the logs the
// batcher holds before it cancels them, see Launch.Abort.
const defaultAbortLogWait = 2 * time.Second

// SessionOption configures a Session, see NewSession.
type SessionOption func(*sessionOptions)

type sessionOptions struct {
	onError          func(error)
	breakerThreshold int
	logBatching      LogBatcherOptions
	noTruncation     bool
	// analytics sends the usage event of StartLaunch; nil with WithoutAnalytics
	analytics *analyticsSender
}

// WithErrorHandler sets a function that is called once for every reporting error, when it happens,
// mostly from a goroutine of the session. It must not block and must not call Session.Flush,
// Session.Close, Launch.Finish or Launch.Abort. The errors are returned by those calls as well.
func WithErrorHandler(h func(error)) SessionOption {
	return func(o *sessionOptions) {
		o.onError = h
	}
}

// WithBreakerThreshold sets the number of transient failures in a row (no answer, or a 5xx) that
// stops the session, 3 by default. A value below 1 disables the breaker.
func WithBreakerThreshold(n int) SessionOption {
	return func(o *sessionOptions) {
		o.breakerThreshold = n
	}
}

// WithLogBatching replaces the defaults of the LogBatcher the session sends its logs with.
func WithLogBatching(opts LogBatcherOptions) SessionOption {
	return func(o *sessionOptions) {
		o.logBatching = opts
	}
}

// WithoutTruncation makes the session send names, uniqueId, descriptions and attributes as given. By
// default they are shortened to the limits of the server (see the Max… constants): names, descriptions
// and attributes with [Truncate] and [TruncateAttributes], the uniqueId with [BoundedID]. The testCaseId
// is never changed, the server shortens it itself.
func WithoutTruncation() SessionOption {
	return func(o *sessionOptions) {
		o.noTruncation = true
	}
}

// WithoutAnalytics turns off the anonymous usage event that StartLaunch sends, see
// [SendLaunchStartEvent]. The environment variable AGENT_NO_ANALYTICS turns it off as well.
func WithoutAnalytics() SessionOption {
	return func(o *sessionOptions) {
		o.analytics = nil
	}
}

// Session reports one launch: it sends the starts, finishes and logs of its items in the order they
// were made, in the background, and keeps the reporting from failing or slowing down the tests.
//
//   - Order: one worker sends the starts and finishes one after the other, in the order of the calls.
//     The UUID of an item is chosen by the client, so StartItem returns at once and children can be
//     started before the start of their parent is answered; they are sent after it. Logs go through
//     the same queue into a LogBatcher, so a log is sent after the start of its item was answered.
//   - Failed starts: when the start of an item fails, its finish, its logs and its descendants are not
//     sent, and each is reported as ErrNotStarted. The server would accept them and drop them later.
//   - Errors: the calls that report never return an error. Every error goes to WithErrorHandler and is
//     returned, once, by the next Flush, Close, Launch.Finish or Launch.Abort.
//   - Breaker: after WithBreakerThreshold transient failures in a row the session stops for good: what
//     is queued is dropped, later calls do nothing, Launch.Finish doesn't finish the launch and returns
//     ErrLaunchNotFinished. The owner of the launch then calls Launch.Abort, which finishes the launch
//     if the server answers again.
//   - Retries: the session repeats nothing itself. With [WithRetry] on the client, starts and finishes
//     are retried inside their call; logs are never sent twice. The session always sets the UUID of an
//     item start, so a retried start is not stored twice.
//   - Limits: names, uniqueId, descriptions and attributes are shortened to the limits of the server,
//     see WithoutTruncation. The requests of the caller are not modified, except the logs, which the
//     session owns once they are given to it.
//   - Analytics: StartLaunch sends one anonymous usage event in the background, see
//     [SendLaunchStartEvent] and WithoutAnalytics. Close waits for it for 3 s from the launch start at
//     most, and not at all when it was sent already.
//
// A session starts its goroutines with StartLaunch or AttachLaunch and stops them in Close,
// Launch.Finish or Launch.Abort; one of them must be called. All methods of Session, Launch and Item
// are safe for concurrent use.
type Session struct {
	client  *ReportingClient
	opts    sessionOptions
	breaker breaker

	// ctx is canceled when the session ends abruptly (the breaker opened, the ctx of Close ended, the
	// logs had their abortLogWait in Abort): the requests under way fail at once. opCtx, of the
	// requests of the worker, is canceled with it and also at the start of Abort.
	ctx      context.Context //nolint:containedctx // the context of the requests of the session
	cancel   context.CancelFunc
	opCtx    context.Context //nolint:containedctx // the context of the requests of the worker
	opCancel context.CancelFunc

	batcher    *LogBatcher
	workerDone chan struct{}
	// abortLogWait bounds the wait of Abort for the logs, see defaultAbortLogWait
	abortLogWait time.Duration
	// end makes Launch.Finish and Launch.Abort run one after the other: they share the open set and
	// the state of the launch. It is a channel, so that the ctx of the caller bounds the wait for it.
	end chan struct{}

	mu        sync.Mutex
	launch    *Launch
	launching bool
	// analytics is the usage event of StartLaunch, nil if none is sent
	analytics *analyticsRun
	queue     []*sessionOp
	// wake wakes the worker up; space is closed and replaced when the full queue gets room
	wake  chan struct{}
	space chan struct{}
	// stopping: the worker stops once the queue is empty
	stopping bool
	// closed: nothing is queued anymore
	closed  bool
	broken  bool
	aborted bool
	// droppedOps and droppedLogs were not sent because the session was canceled or the breaker opened
	droppedOps  int
	droppedLogs int
	// logsDroppedEver counts the dropped logs and is never reset, see Flush
	logsDroppedEver int
	errs            []error
	moreErrs        int

	// open is the open set of Launch.Abort with the order the items got into it; the worker owns it
	// while it runs
	open    map[*Item]uint64
	openSeq uint64
}

// NewSession creates a session that reports with the client. Start or attach the launch to report.
func NewSession(c *ReportingClient, opts ...SessionOption) *Session {
	o := sessionOptions{breakerThreshold: defaultBreakerThreshold, analytics: defaultAnalytics()}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Session{
		client:       c,
		opts:         o,
		breaker:      breaker{threshold: o.breakerThreshold},
		workerDone:   make(chan struct{}),
		end:          make(chan struct{}, 1),
		abortLogWait: defaultAbortLogWait,
		wake:         make(chan struct{}, 1),
		space:        make(chan struct{}),
		open:         map[*Item]uint64{},
	}
}

// Launch is the launch of a Session.
type Launch struct {
	s        *Session
	uuid     string
	attached bool
	// finished is guarded by s.mu
	finished bool
}

// Item is a test item of a Launch: a suite, a test, a step.
type Item struct {
	launch *Launch
	parent *Item
	uuid   string
	name   string
	depth  int
	// foreign items were started by somebody else, see Launch.Item
	foreign bool
	// started is closed when the start was answered, or will never be sent; err is set before
	started chan struct{}
	err     error

	// owned by the worker: ok is true once the start was answered with success; cause is why not
	ok    bool
	cause error
}

// StartLaunch starts the launch and waits for the answer. The UUID of the launch is the one of the
// answer: on a rerun the server answers with the UUID of the launch that runs again. The session owns
// the launch: Launch.Finish or Launch.Abort finish it.
//
// The request is not modified. Its UUID is chosen here if it has none, except for a rerun.
func (s *Session) StartLaunch(ctx context.Context, rq *openapi.StartLaunchRQ) (*Launch, error) {
	if rq == nil {
		return nil, errors.New("start launch: no request")
	}
	if err := s.reserveLaunch(); err != nil {
		return nil, err
	}

	body := *rq
	if !body.GetRerun() && body.Uuid == "" {
		body.Uuid = newUUID()
	}
	if !s.opts.noTruncation {
		body.Name = Truncate(body.Name, MaxLaunchNameLength)
		body.Description = truncatePtr(body.Description, MaxDescriptionLength)
		body.Attributes = TruncateAttributes(body.Attributes)
	}
	rs, err := s.client.StartLaunch(ctx, &body)
	if err == nil && rs.GetId() == "" {
		err = errors.New("the response has no launch UUID")
	}
	if err != nil {
		s.mu.Lock()
		s.launching = false
		s.mu.Unlock()
		return nil, fmt.Errorf("start launch %q: %w", body.Name, err)
	}

	l := &Launch{s: s, uuid: rs.GetId()}
	if err := s.begin(l, rq.Attributes); err != nil {
		// the server has the launch, but nothing reports into it: the caller may finish it with the client
		return nil, fmt.Errorf(
			"start launch %q: the session was closed while the launch was started, launch %s is left: %w: %w",
			body.Name,
			l.uuid,
			err,
			ErrLaunchNotFinished,
		)
	}
	return l, nil
}

// AttachLaunch reports into a launch started elsewhere: another process, a shard of a CI job. No
// request is sent; the UUID is not checked (see ReportingClient.GetLaunchByUUID). The session never
// finishes an attached launch. The error is for misuse only: an empty UUID, a second launch.
func (s *Session) AttachLaunch(uuid string) (*Launch, error) {
	if uuid == "" {
		return nil, errors.New("attach launch: empty launch UUID")
	}
	if err := s.reserveLaunch(); err != nil {
		return nil, err
	}
	l := &Launch{s: s, uuid: uuid, attached: true}
	if err := s.begin(l, nil); err != nil {
		return nil, err
	}
	return l, nil
}

// reserveLaunch makes sure the session gets only one launch.
func (s *Session) reserveLaunch() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return ErrSessionClosed
	case s.launch != nil || s.launching:
		return errors.New("the session has a launch already")
	}
	s.launching = true
	return nil
}

// begin starts the worker and the batcher for the launch, and for a launch the session started (not
// an attached one) the usage event with the agent of its attributes. It fails with ErrSessionClosed
// when Close came while the launch was started: Close has returned already, so no goroutine may start.
func (s *Session) begin(l *Launch, attributes []openapi.ItemAttributesRQ) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launching = false
	if s.closed {
		return ErrSessionClosed
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.opCtx, s.opCancel = context.WithCancel(s.ctx)
	s.batcher = NewLogBatcher(s.ctx, s.client, s.opts.logBatching)
	s.batcher.begin = s.breaker.generation
	s.batcher.observe = s.observeBatch
	s.launch = l
	go s.work()
	if !l.attached {
		s.analytics = s.opts.analytics.start(agentFromAttributes(attributes))
	}
	return nil
}

// waitAnalytics waits for the usage event until ctx ends (see analyticsRun.wait); an ended ctx cancels
// it at once.
func (s *Session) waitAnalytics(ctx context.Context) {
	s.mu.Lock()
	run := s.analytics
	s.mu.Unlock()
	run.wait(ctx)
}

// started reports whether StartLaunch or AttachLaunch succeeded.
func (s *Session) started() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.launch != nil
}

// Flush waits until everything queued before the call is answered and all log requests have ended, or
// ctx is done. It returns the errors not yet returned by Flush, Close, Launch.Finish or Launch.Abort.
// The session keeps running, also when ctx ended first. With the breaker open it returns at once. When
// the session stops before everything queued before the call was sent (an Abort, the breaker, the ctx
// of Close), the error matches ErrSessionClosed (ErrBreakerOpen with the breaker open).
func (s *Session) Flush(ctx context.Context) error {
	if !s.started() {
		return s.takeErrors()
	}
	s.mu.Lock()
	closed, broken := s.closed, s.broken
	s.mu.Unlock()
	switch {
	case broken:
		return s.flushResult(nil)
	case closed:
		return s.flushResult(ErrSessionClosed)
	}

	s.mu.Lock()
	droppedBefore := s.logsDroppedEver
	s.mu.Unlock()
	barrier := &sessionOp{kind: opBarrier, done: make(chan struct{})}
	if err := s.enqueue(ctx, barrier); err != nil {
		return s.flushResult(err)
	}
	select {
	case <-barrier.done:
	case <-ctx.Done():
		return s.flushResult(fmt.Errorf("flush: %w", ctx.Err()))
	}
	if barrier.dropped {
		// the worker stopped before it got there: what was queued before was not sent either
		return s.flushResult(
			fmt.Errorf("flush: not everything queued before was sent: %w", s.dropReason()),
		)
	}
	if err := s.batcher.Sync(ctx); err != nil {
		return s.flushResult(fmt.Errorf("flush: %w", err))
	}
	s.mu.Lock()
	logsDropped := s.logsDroppedEver > droppedBefore
	s.mu.Unlock()
	if logsDropped {
		// canceled by an Abort, the breaker or the ctx of Close while Flush waited for them
		return s.flushResult(fmt.Errorf("flush: logs were dropped: %w", s.dropReason()))
	}
	return s.flushResult(nil)
}

// flushResult joins err with the errors not yet returned, and with ErrBreakerOpen when the breaker is
// open: a Flush after that never succeeds.
func (s *Session) flushResult(err error) error {
	errs := errors.Join(err, s.takeErrors())
	s.mu.Lock()
	broken := s.broken
	s.mu.Unlock()
	if broken && !errors.Is(errs, ErrBreakerOpen) {
		errs = errors.Join(ErrBreakerOpen, errs)
	}
	return errs
}

// Close sends what is queued and waits for it, like Flush, then stops the goroutines of the session.
// When ctx ends first, the requests under way are canceled and the rest is dropped. No goroutine of
// the session is left when Close returns. It returns the errors not yet returned. Close never
// finishes the launch, see Launch.Finish. Further calls return at once.
func (s *Session) Close(ctx context.Context) error {
	err := s.shutdown(ctx, false)
	s.waitAnalytics(ctx)
	return s.result(err)
}

// shutdown stops accepting operations and waits for the worker to stop, with abort after dropping the
// queue and canceling the request under way; the logs then get abortLogWait. When ctx ends first,
// the session is canceled.
func (s *Session) shutdown(ctx context.Context, abort bool) error {
	s.mu.Lock()
	s.closed = true
	if s.launch == nil {
		s.mu.Unlock()
		return nil
	}
	s.stopping = true
	var dropped []*sessionOp
	if abort {
		s.aborted = true
		dropped = s.takeQueue()
	}
	s.signal()
	s.mu.Unlock()

	var logsWaited <-chan time.Time
	if abort {
		s.opCancel()
		// the worker must not wait for a slot of the batcher behind log requests that hang
		s.batcher.detach()
		s.drop(dropped, false)
		timer := time.NewTimer(s.abortLogWait)
		defer timer.Stop()
		logsWaited = timer.C
	}
	// done already: an expired ctx changes nothing
	select {
	case <-s.workerDone:
		return nil
	default:
	}
	select {
	case <-s.workerDone:
		return nil
	case <-logsWaited:
		// the logs had their time: the rest is canceled and counted, see Launch.Abort
		s.cancel()
		<-s.workerDone
		return nil
	case <-ctx.Done():
		s.cancel()
		<-s.workerDone
		return fmt.Errorf("closing the reporting session: %w", ctx.Err())
	}
}

// result joins err with the errors not yet returned and with what was dropped.
func (s *Session) result(err error) error {
	s.mu.Lock()
	ops, logs := s.droppedOps, s.droppedLogs
	s.droppedOps, s.droppedLogs = 0, 0
	broken := s.broken
	s.mu.Unlock()

	errs := []error{err}
	if ops > 0 || logs > 0 {
		reason := ErrSessionClosed
		if broken {
			reason = ErrBreakerOpen
		}
		errs = append(
			errs,
			fmt.Errorf("%d reporting operations and %d logs were not sent: %w", ops, logs, reason),
		)
	}
	errs = append(errs, s.takeErrors())
	return errors.Join(errs...)
}

// report keeps an error for the next call that returns errors and passes it to the error handler.
func (s *Session) report(err error) {
	s.mu.Lock()
	if len(s.errs) < sessionKeptErrors {
		s.errs = append(s.errs, err)
	} else {
		s.moreErrs++
	}
	s.mu.Unlock()

	if s.opts.onError != nil {
		s.opts.onError(err)
	}
}

// takeErrors returns the errors kept so far and forgets them.
func (s *Session) takeErrors() error {
	s.mu.Lock()
	errs, more := s.errs, s.moreErrs
	s.errs, s.moreErrs = nil, 0
	s.mu.Unlock()

	if more > 0 {
		errs = append(errs, fmt.Errorf("and %d more reporting errors", more))
	}
	return errors.Join(errs...)
}

func (s *Session) aborting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborted
}

// dropReason is the error of an operation that is not sent anymore.
func (s *Session) dropReason() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return ErrBreakerOpen
	}
	return ErrSessionClosed
}

// UUID is the UUID of the launch.
func (l *Launch) UUID() string {
	return l.uuid
}

// StartItem queues the start of a test item and returns at once. parent is nil for an item at the
// root of the launch. The request is not modified: the session sends a copy with the launch UUID, a
// UUID chosen by the client if it has none, and the limits applied (see WithoutTruncation).
//
// When the session is closed or its breaker is open, nothing is queued; Item.Wait tells.
func (l *Launch) StartItem(parent *Item, rq *openapi.StartTestItemRQ) *Item {
	s := l.s
	body := openapi.StartTestItemRQ{}
	if rq != nil {
		body = *rq
	}
	body.LaunchUuid = l.uuid
	if body.Uuid == "" {
		body.Uuid = newUUID()
	}
	if !s.opts.noTruncation {
		body.Name = Truncate(body.Name, MaxItemNameLength)
		body.Description = truncatePtr(body.Description, MaxDescriptionLength)
		body.Attributes = TruncateAttributes(body.Attributes)
		if body.UniqueId != nil {
			body.UniqueId = openapi.PtrString(BoundedID(*body.UniqueId, MaxUniqueIDLength))
		}
	}

	it := &Item{
		launch:  l,
		parent:  parent,
		uuid:    body.Uuid,
		name:    body.Name,
		started: make(chan struct{}),
	}
	if parent != nil {
		it.depth = parent.depth + 1
	}
	if err := s.enqueue(
		context.Background(),
		&sessionOp{kind: opStart, item: it, start: &body},
	); err != nil {
		it.cause = err
		it.err = fmt.Errorf("start item %q (%s): %w", it.name, it.uuid, err)
		close(it.started)
		if errors.Is(err, ErrSessionClosed) {
			s.report(it.err)
		}
	}
	return it
}

// Item returns a handle of an item that somebody else started: another process, an earlier session.
// Items can be started under it, it can get logs and be finished. Item.Wait returns nil at once, and
// Launch.Abort never finishes it.
func (l *Launch) Item(uuid string) *Item {
	it := &Item{
		launch:  l,
		uuid:    uuid,
		foreign: true,
		ok:      true,
		started: make(chan struct{}),
	}
	close(it.started)
	return it
}

// Log queues a log of the launch itself and returns at once. The session sets the launch UUID of the
// log and owns it from here on: it must not be changed after the call. The name of an attachment
// must be the File.Name of the log, see ReportingClient.SaveLogBatch.
func (l *Launch) Log(rq *openapi.SaveLogRQ, files ...Multipart) {
	l.log(nil, rq, files)
}

func (l *Launch) log(it *Item, rq *openapi.SaveLogRQ, files []Multipart) {
	if rq == nil {
		return
	}
	rq.LaunchUuid = l.uuid
	if it != nil {
		rq.ItemUuid = openapi.PtrString(it.uuid)
	} else {
		rq.ItemUuid = nil
	}
	if err := l.s.enqueue(
		context.Background(),
		&sessionOp{kind: opLog, item: it, log: rq, files: files},
	); errors.Is(
		err,
		ErrSessionClosed,
	) {
		l.s.report(fmt.Errorf("log: %w", err))
	}
}

// Finish closes the session (see Session.Close) and finishes the launch. The finish is sent even if
// items or logs failed; their errors are returned with the result. Once the launch is finished, or
// Launch.Abort or Launch.AbortItems was called, Finish sends nothing and returns ErrSessionClosed.
//
// The launch is not finished when ctx ended before everything was sent, when the breaker is open or
// when the finish request fails: the error then matches ErrLaunchNotFinished, and the caller decides
// about Launch.Abort. An attached launch is not finished: Finish then only closes the session and
// returns ErrLaunchAttached.
//
// The request is not modified; the limits are applied to a copy.
func (l *Launch) Finish(
	ctx context.Context,
	rq *openapi.FinishExecutionRQ,
) (*openapi.FinishLaunchRS, error) {
	s := l.s
	closeErr := s.Close(ctx)
	if l.attached {
		return nil, errors.Join(ErrLaunchAttached, closeErr)
	}

	// not under end while the queue drains: Abort must be able to stop that
	if err := s.lockEnd(ctx); err != nil {
		if s.aborting() {
			// the Abort under way finishes the launch
			return nil, errors.Join(
				fmt.Errorf(
					"finish launch %s: the session was aborted, the launch is finished by Abort or the owner: %w",
					l.uuid,
					ErrSessionClosed,
				),
				closeErr,
				err,
			)
		}
		return nil, errors.Join(ErrLaunchNotFinished, closeErr, err)
	}
	defer s.unlockEnd()
	s.mu.Lock()
	broken, aborted, finished := s.broken, s.aborted, l.finished
	s.mu.Unlock()
	switch {
	case finished:
		return nil, errors.Join(
			fmt.Errorf(
				"finish launch %s: the launch is finished already: %w",
				l.uuid,
				ErrSessionClosed,
			),
			closeErr,
		)
	case aborted:
		return nil, errors.Join(
			fmt.Errorf(
				"finish launch %s: the session was aborted, the launch is finished by Abort or the owner: %w",
				l.uuid,
				ErrSessionClosed,
			),
			closeErr,
		)
	}
	if broken || ctx.Err() != nil {
		errs := []error{ErrLaunchNotFinished, closeErr}
		if broken && !errors.Is(closeErr, ErrBreakerOpen) {
			errs = append(errs, ErrBreakerOpen)
		}
		if err := ctx.Err(); err != nil && !errors.Is(closeErr, err) {
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}

	body := openapi.FinishExecutionRQ{}
	if rq != nil {
		body = *rq
	}
	if !s.opts.noTruncation {
		body.Description = truncatePtr(body.Description, MaxDescriptionLength)
		body.Attributes = TruncateAttributes(body.Attributes)
	}
	rs, err := s.client.FinishLaunch(ctx, l.uuid, &body)
	if err != nil {
		return nil, errors.Join(
			closeErr,
			fmt.Errorf("finish launch %s: %w: %w", l.uuid, ErrLaunchNotFinished, err),
		)
	}
	s.mu.Lock()
	l.finished = true
	s.mu.Unlock()
	return rs, closeErr
}

// Abort ends the reporting of a run that did not end normally (a signal, a reporting error, a
// Finish that returned ErrLaunchNotFinished): it drops what is queued and not sent yet, cancels the
// request under way and closes the session. The log requests under way and the logs the batcher holds
// get a short time (2 s, less if ctx ends first) to be sent; then they are canceled, so that a log
// endpoint that hangs doesn't hold up the rest. Then, from the calling goroutine, it finishes with
// status and endTime the items the session started and did not finish, innermost first, and the
// launch, unless it is attached or finished already.
//
// Dropped operations are not reported as errors: the items they concern are finished with status.
// Logs that were not sent are counted in one error that matches ErrSessionClosed (ErrBreakerOpen with
// the breaker open). An item finish that gets no answer (or a 5xx) leaves the item open and Abort goes
// on with the next one. It gives up when as many item finishes in a row failed that way as
// WithBreakerThreshold allows (3 if the breaker is disabled; the same after the breaker opened), or
// when ctx ends, also while it waits for a Finish under way. Then the launch is not finished and the
// error matches ErrLaunchNotFinished; so does a failed launch finish.
// Otherwise the launch finish is sent, even if some items could not be finished, so that the launch is
// not left In Progress. Abort may be called after Close or a failed Finish, and more than once: the
// items still open are tried again. A Finish that runs at the same time waits for it and sends nothing.
func (l *Launch) Abort(ctx context.Context, status Status, endTime time.Time) error {
	return l.abort(ctx, status, endTime, true)
}

// AbortItems is Launch.Abort without the finish of the launch, for an owner that finishes the launch
// itself, with ReportingClient.FinishLaunch and a time budget of its own: a server that hangs on the
// items then can't use up the time the launch needs. Everything else is as in Abort: the queue is
// dropped, the logs get their short time, the open items are finished, it gives up after the same
// number of failures in a row or when ctx ends, and a Finish that runs at the same time or later sends
// nothing and returns ErrSessionClosed. Its error never matches ErrLaunchNotFinished, as the launch is
// not its business; items whose finish got no answer (or a 5xx) stay open and a later AbortItems or
// Abort tries them again. The session does not learn whether the owner finished the launch, so an
// Abort after AbortItems sends the launch finish again; call it only when the finish of the owner
// failed.
func (l *Launch) AbortItems(ctx context.Context, status Status, endTime time.Time) error {
	return l.abort(ctx, status, endTime, false)
}

// abort is Abort; without finishLaunch (AbortItems) it does not finish the launch.
func (l *Launch) abort(
	ctx context.Context,
	status Status,
	endTime time.Time,
	finishLaunch bool,
) error {
	s := l.s
	// before end: a Finish that waits for the queue to drain is released by the drop
	errs := []error{s.shutdown(ctx, true)}
	// an abnormal end doesn't wait for the usage event
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.waitAnalytics(canceled)
	if err := s.lockEnd(ctx); err != nil {
		if finishLaunch {
			errs = append(errs, ErrLaunchNotFinished)
		}
		return errors.Join(append(errs, err, s.takeErrors())...)
	}
	defer s.unlockEnd()

	reason := s.dropReason()
	s.mu.Lock()
	logs := s.droppedLogs
	s.droppedOps, s.droppedLogs = 0, 0
	s.mu.Unlock()
	if logs > 0 {
		errs = append(errs, fmt.Errorf("%d logs were not sent: %w", logs, reason))
	}

	// a dead server must not cost a timeout per open item
	budget := s.breaker.threshold
	if budget < 1 {
		budget = defaultBreakerThreshold
	}
	failures := 0
	for _, it := range s.openItems() {
		_, err := s.client.FinishTest(ctx, it.uuid, &openapi.FinishTestItemRQ{
			EndTime:    endTime,
			Status:     status.Ptr(),
			LaunchUuid: l.uuid,
		})
		if err == nil {
			failures = 0
			s.removeOpen(it)
			continue
		}
		errs = append(errs, fmt.Errorf("finish item %q (%s): %w", it.name, it.uuid, err))
		if ctx.Err() != nil {
			return l.gaveUp(errs, finishLaunch, ctx.Err())
		}
		if classifyResult(ctx, err) != breakerFailure {
			// answered: trying again can't help
			failures = 0
			s.removeOpen(it)
			continue
		}
		// no answer: the item stays open for the next call
		if failures++; failures >= budget {
			return l.gaveUp(
				errs,
				finishLaunch,
				fmt.Errorf("%d item finishes in a row failed", failures),
			)
		}
	}

	s.mu.Lock()
	finish := finishLaunch && !l.attached && !l.finished
	s.mu.Unlock()
	if finish {
		_, err := s.client.FinishLaunch(ctx, l.uuid, &openapi.FinishExecutionRQ{
			EndTime: endTime,
			Status:  status.Ptr(),
		})
		if err != nil {
			errs = append(
				errs,
				fmt.Errorf("finish launch %s: %w: %w", l.uuid, ErrLaunchNotFinished, err),
			)
		} else {
			s.mu.Lock()
			l.finished = true
			s.mu.Unlock()
		}
	}
	return errors.Join(append(errs, s.takeErrors())...)
}

// gaveUp is the result of an abort that stopped before the launch finish.
func (l *Launch) gaveUp(errs []error, finishLaunch bool, why error) error {
	if finishLaunch {
		why = fmt.Errorf("abort of launch %s gave up: %w: %w", l.uuid, ErrLaunchNotFinished, why)
	} else {
		why = fmt.Errorf("abort of the items of launch %s gave up: %w", l.uuid, why)
	}
	return errors.Join(append(errs, why, l.s.takeErrors())...)
}

// lockEnd takes end, see Session.end, unless ctx ends first.
func (s *Session) lockEnd(ctx context.Context) error {
	// free: an ended ctx changes nothing
	select {
	case s.end <- struct{}{}:
		return nil
	default:
	}
	select {
	case s.end <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the Launch.Finish or Launch.Abort under way: %w", ctx.Err())
	}
}

func (s *Session) unlockEnd() {
	<-s.end
}

// UUID is the UUID of the item, chosen by the client when the item was started.
func (i *Item) UUID() string {
	return i.uuid
}

// Log queues a log of the item and returns at once. The session sets the launch and item UUIDs of the
// log and owns it from here on, see Launch.Log. The log is sent after the start of the item was
// answered, and not at all if the start failed.
func (i *Item) Log(rq *openapi.SaveLogRQ, files ...Multipart) {
	i.launch.log(i, rq, files)
}

// Finish queues the finish of the item and returns at once. It is sent after everything queued before,
// i.e. after the finishes of its children if they were made before. An item may be finished again
// (a container that got more children). The request is not modified; the session sends a copy with
// the launch UUID and the limits applied.
func (i *Item) Finish(rq *openapi.FinishTestItemRQ) {
	s := i.launch.s
	body := openapi.FinishTestItemRQ{EndTime: time.Now()}
	if rq != nil {
		body = *rq
	}
	body.LaunchUuid = i.launch.uuid
	if !s.opts.noTruncation {
		body.Description = truncatePtr(body.Description, MaxDescriptionLength)
		body.Attributes = TruncateAttributes(body.Attributes)
	}
	if err := s.enqueue(
		context.Background(),
		&sessionOp{kind: opFinish, item: i, finish: &body},
	); errors.Is(
		err,
		ErrSessionClosed,
	) {
		s.report(fmt.Errorf("finish item %q (%s): %w", i.name, i.uuid, err))
	}
}

// Wait blocks until the start of the item is answered, or ctx is done, and returns its error: the
// error of the request, ErrNotStarted when a parent was not started, ErrSessionClosed or
// ErrBreakerOpen when the start was not sent. Use it before the UUID of the item is given to another
// process. It waits for the answer only: the server stores the item a moment later.
func (i *Item) Wait(ctx context.Context) error {
	select {
	case <-i.started:
		return i.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// truncatePtr applies Truncate to an optional string; the given string is not modified.
func truncatePtr(s *string, limit int) *string {
	if s == nil {
		return nil
	}
	return openapi.PtrString(Truncate(*s, limit))
}

package commands

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	gorppkg "github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

const (
	logsBatchSize = 10
	// maxLogBatchesInFlight limits concurrent log upload requests.
	maxLogBatchesInFlight = 4
)

// test2json action values as defined by the Go testing/cmd/test2json package.
const (
	testActionStart  = "start"
	testActionRun    = "run"
	testActionOutput = "output"
	testActionPass   = "pass"
	testActionFail   = "fail"
	testActionSkip   = "skip"
	testActionPause  = "pause"
	testActionCont   = "cont"
)

// test2json OutputType values (Go 1.27+); see cmd/test2json documentation.
const (
	testOutputTypeFrame         = "frame"
	testOutputTypeError         = "error"
	testOutputTypeErrorContinue = "error-continue"
)

// panicPrefix starts the message of a panic that ends the test binary ("panic: test timed out ..." too).
// The runtime prints it, and the goroutine traces after it, with no OutputType, even in Go 1.27+.
const panicPrefix = "panic: "

// testEvent represents a golang test event string
// The Action field is one of a fixed set of action descriptions:
//
//	start  - the test binary is about to be executed
//	run    - the test has started running
//	pause  - the test has been paused
//	cont   - the test has continued running
//	pass   - the test passed
//	bench  - the benchmark printed log output but did not fail
//	fail   - the test or benchmark failed
//	output - the test printed output
//	skip   - the test was skipped or the package contained no tests
//
// OutputType is set on action == "output" in Go 1.27+ (blank, "frame", "error", "error-continue").
type testEvent struct {
	Time        time.Time `json:"time"` // encodes as an RFC3339-format string
	Action      string    `json:"action"`
	Package     string    `json:"package"`
	Test        string    `json:"test"`
	Elapsed     float64   `json:"elapsed"` // seconds
	Output      string    `json:"output"`
	OutputType  string    `json:"OutputType,omitempty"`
	FailedBuild string    `json:"FailedBuild,omitempty"`
}

type reporter struct {
	ctx        context.Context
	input      <-chan *testEvent
	client     *gorppkg.ReportingClient
	launchName string
	launchUUID string
	failed     bool
	// openItems are the started, not yet finished items (suites and tests) in start order
	openItems        []string
	launchAttributes []openapi.ItemAttributesRQ
	tests            map[string]string
	// paused are the tests that called t.Parallel() and wait for their turn; they cannot have subtests
	// started while paused, so a test named like them ("a/b" next to a paused "a") is not their child
	paused map[string]bool
	// parents maps a started test to its parent test ("" when its parent is the package suite)
	parents       map[string]string
	suites        map[string]string
	logs          []*openapi.SaveLogRQ
	logsBatchSize int
	errGroup      errgroup.Group
	reportEmpty   bool
	// skippedIssue keeps skipped tests "To Investigate" (true, ReportPortal's default) or marks them "No Defect"
	skippedIssue bool
	// legacyItems reports tests as before: TEST items, subtests flat under the package suite (deprecated)
	legacyItems bool
	// launchLink is the UI link of the finished launch, as returned by ReportPortal
	launchLink  string
	description string
	mode        gorppkg.LaunchMode
	// rerun reports into an existing launch: the latest one with the same name, or rerunOf if set
	rerun   bool
	rerunOf string
	// agentVersion is gorp's version, sent with the usage event of the launch start
	agentVersion string
	// analyticsDone is closed when the usage event of the launch start was sent; nil if none was started
	analyticsDone chan struct{}
	// panicLog is the ERROR log that collects a panic and its goroutine traces while they are being printed;
	// panicTest is the package and test it belongs to (see panicKey). nil when no panic block is open.
	panicLog  *openapi.SaveLogRQ
	panicTest string
}

// reporterOptions are the optional settings of the test2json reporter.
type reporterOptions struct {
	reportEmpty  bool
	skippedIssue bool
	legacyItems  bool
	agentVersion string
	attributes   []string
	description  string
	// mode is the launch mode; empty means DEFAULT
	mode gorppkg.LaunchMode
	// rerun reports into the latest launch with the same name; rerunOf names the launch and implies rerun
	rerun   bool
	rerunOf string
}

func newReporter(
	ctx context.Context,
	input <-chan *testEvent,
	client *gorppkg.ReportingClient,
	launchName string,
	opts reporterOptions,
) *reporter {
	attributes := parseAttributes(opts.attributes)
	attributes = append(attributes, gorppkg.SystemAttributes(agentName, opts.agentVersion)...)
	attributes = append(attributes, gorppkg.SkippedIssueAttribute(opts.skippedIssue))
	r := &reporter{
		ctx:              ctx,
		input:            input,
		launchName:       launchName,
		launchAttributes: attributes,
		client:           client,
		tests:            map[string]string{},
		paused:           map[string]bool{},
		parents:          map[string]string{},
		suites:           map[string]string{},
		logs:             []*openapi.SaveLogRQ{},
		logsBatchSize:    logsBatchSize,
		reportEmpty:      opts.reportEmpty,
		skippedIssue:     opts.skippedIssue,
		description:      opts.description,
		mode:             opts.mode,
		rerun:            opts.rerun || opts.rerunOf != "",
		rerunOf:          opts.rerunOf,
		agentVersion:     opts.agentVersion,
		legacyItems:      opts.legacyItems,
	}
	if r.mode == "" {
		r.mode = gorppkg.LaunchModes.Default
	}
	if opts.legacyItems {
		slog.Warn("--legacy-test-items is deprecated and will be removed in v6: " +
			"ReportPortal shows no statistics for TEST items")
	}
	r.errGroup.SetLimit(maxLogBatchesInFlight)

	return r
}

func (r *reporter) reportEvent(ev *testEvent) error {
	if ev.Action != testActionOutput {
		// a panic's output ends with the test's (or the package's) result
		r.panicLog = nil
	}
	var err error
	switch ev.Action {
	case testActionStart:
		if r.reportEmpty {
			_, err = r.startSuite(ev)
		}
	case testActionRun:
		err = r.startTest(ev)
	case testActionOutput:
		r.log(ev)
	case testActionPass:
		err = r.finish(ev, gorppkg.Statuses.Passed)
	case testActionFail:
		err = r.finish(ev, gorppkg.Statuses.Failed)
	case testActionSkip:
		err = r.finish(ev, gorppkg.Statuses.Skipped)
	case testActionPause:
		r.paused[r.getTestName(ev)] = true
	case testActionCont:
		delete(r.paused, r.getTestName(ev))
	}
	return err
}

func (r *reporter) receive() error {
	// the usage event never outlives the reporting; it is bounded by its own timeout
	defer r.waitAnalytics()
	prevEventTime := time.Now()
	for ev := range r.input {
		// start launch once
		// when first event comes
		if r.launchUUID == "" {
			if err := r.startLaunch(ev.Time); err != nil {
				slog.Error(err.Error())
				return err
			}
		}

		// report event to ReportPortal
		if err := r.reportEvent(ev); err != nil {
			r.interrupt(prevEventTime)
			return err
		}

		// remember last's event time
		// for RP's finishLaunch
		prevEventTime = ev.Time
	}

	// the input ended because we were canceled, not because the test run is complete
	if r.ctx.Err() != nil {
		r.interrupt(prevEventTime)
		return r.ctx.Err()
	}

	// make sure we flush all logs that are left
	r.flushLogs(true)
	// wait for all log batch goroutines and surface any failures
	if err := r.errGroup.Wait(); err != nil {
		r.interrupt(prevEventTime)
		return fmt.Errorf("reporting logs: %w", err)
	}

	// finish launch if started
	if r.launchUUID != "" {
		status := gorppkg.Statuses.Passed
		if r.failed {
			status = gorppkg.Statuses.Failed
		}
		if err := r.finishLaunch(r.ctx, status, prevEventTime); err != nil {
			return err
		}
	}
	return nil
}

// interrupt makes a best-effort attempt to deliver buffered logs and to finish the launch as
// INTERRUPTED, so it does not stay IN_PROGRESS forever after a mid-stream failure.
func (r *reporter) interrupt(endTime time.Time) {
	if r.launchUUID == "" {
		return
	}
	// the original context may be the reason we are here
	ctx := context.WithoutCancel(r.ctx)

	r.flushLogs(true)
	if err := r.errGroup.Wait(); err != nil {
		slog.Warn("unable to report remaining logs", "error", err)
	}
	// ReportPortal calculates the status of a launch that still has running items on its own (FAILED),
	// so finish them first, innermost first, to keep the INTERRUPTED status of the launch.
	for len(r.openItems) > 0 {
		id := r.openItems[len(r.openItems)-1]
		if err := r.finishItem(ctx, id, endTime, gorppkg.Statuses.Interrupted); err != nil {
			slog.Warn("unable to finish interrupted item", "item", id, "error", err)
		}
	}
	if err := r.finishLaunch(ctx, gorppkg.Statuses.Interrupted, endTime); err != nil {
		slog.Warn("unable to finish interrupted launch", "error", err)
	}
}

func (r *reporter) startSuite(ev *testEvent) (string, error) {
	rs, err := r.client.StartTest(r.ctx, &openapi.StartTestItemRQ{
		Name:       ev.Package,
		StartTime:  ev.Time,
		LaunchUuid: r.launchUUID,
		HasStats:   openapi.PtrBool(true),
		Type:       string(gorppkg.TestItemTypes.Suite),
		Retry:      openapi.PtrBool(false),
	})
	if err != nil {
		return "", err
	}
	id, err := entryID(rs)
	if err != nil {
		return "", err
	}
	r.suites[ev.Package] = id
	r.openItems = append(r.openItems, id)
	return id, nil
}

// startTest starts a test as a STEP: ReportPortal counts executions (total, passed, failed, skipped)
// only for STEP items without children, and only those get "To Investigate". A subtest is started
// as a child of its parent test, so the parent stops being counted once it has subtests and every
// test case is counted exactly once.
func (r *reporter) startTest(ev *testEvent) error {
	testID := r.getTestName(ev)
	parentTest, name := r.parentOf(ev)
	itemType := gorppkg.TestItemTypes.Step
	if r.legacyItems {
		// as before: every test, subtests included, is a TEST under the package suite, named by its full name
		parentTest, name, itemType = "", ev.Test, gorppkg.TestItemTypes.Test
	}
	parentID := r.tests[parentTest]
	if parentTest == "" {
		suiteID, found := r.suites[ev.Package]
		if !found {
			if r.reportEmpty {
				return fmt.Errorf("unable to find suiteID for package: %s", ev.Package)
			}
			var err error
			suiteID, err = r.startSuite(ev)
			if err != nil {
				return err
			}
		}
		parentID = suiteID
	}
	rs, err := r.client.StartChildTest(r.ctx, parentID, &openapi.StartTestItemRQ{
		Name:       name,
		StartTime:  ev.Time,
		LaunchUuid: r.launchUUID,
		HasStats:   openapi.PtrBool(true),
		UniqueId:   openapi.PtrString(testID),
		CodeRef:    openapi.PtrString(testID),
		TestCaseId: openapi.PtrString(testID),
		Type:       string(itemType),
		Retry:      openapi.PtrBool(false),
	})
	if err != nil {
		return err
	}
	id, err := entryID(rs)
	if err != nil {
		return err
	}
	r.tests[testID] = id
	r.parents[testID] = parentTest
	r.openItems = append(r.openItems, id)
	return nil
}

// parentOf finds the running test that ev is a subtest of and returns its name (package-qualified, as
// in r.tests) together with the name of ev relative to it ("TestA/b/c" under "TestA/b" is "c"). For a
// top-level test, or when no running parent is found, the parent is empty and the name is the full
// test name.
//
// Subtest names may contain "/" themselves, so every running test whose name is a prefix of ev's is a
// candidate. A test that already finished or is paused in t.Parallel() cannot be the parent:
// t.Run("c/d") after a finished t.Run("c") is a sibling of "c". Neither can a test that has a running
// subtest: it is blocked in t.Run, or its body has returned and its parallel subtests run. Of the
// remaining candidates the longest wins.
//
// test2json cannot always tell more: with parallel siblings "a" and "a/b" both running, "a/b/c" is
// either t.Run("b/c") of "a" or t.Run("c") of "a/b", and the stream is the same for both. The
// longest prefix picks "a/b". When that is wrong, the test is shown under its sibling, but every
// test case is still counted exactly once; any other choice would count one test case too many.
func (r *reporter) parentOf(ev *testEvent) (string, string) {
	var candidates []int // indexes of "/" in ev.Test that end the name of a candidate, longest first
	for i := strings.LastIndex(ev.Test, "/"); i > 0; i = strings.LastIndex(ev.Test[:i], "/") {
		if r.isRunning(ev.Package + "/" + ev.Test[:i]) {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return "", ev.Test
	}
	parent := candidates[0]
	for _, i := range candidates {
		if !r.hasRunningSubtest(ev.Package + "/" + ev.Test[:i]) {
			parent = i
			break
		}
	}
	// when every candidate has a running subtest (t.Run called from a goroutine), the longest one stays
	return ev.Package + "/" + ev.Test[:parent], ev.Test[parent+1:]
}

// isRunning reports whether the test is started, not finished and not paused in t.Parallel().
func (r *reporter) isRunning(test string) bool {
	id, ok := r.tests[test]
	return ok && !r.paused[test] && slices.Contains(r.openItems, id)
}

// hasRunningSubtest reports whether one of the test's direct subtests is running.
func (r *reporter) hasRunningSubtest(test string) bool {
	for child, parent := range r.parents {
		if parent == test && r.isRunning(child) {
			return true
		}
	}
	return false
}

func logLevelForOutputType(outputType string) string {
	switch outputType {
	case testOutputTypeError, testOutputTypeErrorContinue:
		return gorppkg.LogLevelError
	default:
		return gorppkg.LogLevelInfo
	}
}

func shouldMergeOutput(ev *testEvent) bool {
	if ev.OutputType == testOutputTypeErrorContinue {
		return true
	}
	// Legacy fallback for Go < 1.27 streams without OutputType.
	if ev.OutputType == "" {
		return strings.HasPrefix(strings.TrimLeft(ev.Output, " "), "\t")
	}
	return false
}

func (r *reporter) log(ev *testEvent) {
	if ev.Output == "" {
		return
	}
	if r.continuePanic(ev) {
		return
	}
	if shouldMergeOutput(ev) && len(r.logs) > 0 {
		lastLog := r.logs[len(r.logs)-1]
		lastLog.Message = openapi.PtrString(lastLog.GetMessage() + "\n" + ev.Output)
		lastLog.Level = openapi.PtrString(gorppkg.LogLevelError)
		return
	}

	rq := &openapi.SaveLogRQ{
		LaunchUuid: r.launchUUID,
		Level:      openapi.PtrString(logLevelForOutputType(ev.OutputType)),
		Time:       ev.Time,
		Message:    openapi.PtrString(ev.Output),
	}
	if itemUUID := r.logItemUUID(ev); itemUUID != "" {
		rq.ItemUuid = openapi.PtrString(itemUUID)
	}
	r.logs = append(r.logs, rq)
	if startsPanic(ev) {
		// keep the log out of the next batch until the traces that follow are added to it
		rq.Level = openapi.PtrString(gorppkg.LogLevelError)
		r.panicLog, r.panicTest = rq, panicKey(ev)
		return
	}
	r.flushLogs(false)
}

// startsPanic reports whether ev is the first line of a panic that ends the test binary. A t.Log line
// that happens to contain "panic: " is indented with its file and line, so it never matches.
func startsPanic(ev *testEvent) bool {
	return ev.OutputType == "" && strings.HasPrefix(ev.Output, panicPrefix)
}

func panicKey(ev *testEvent) string {
	return ev.Package + "\x00" + ev.Test
}

// continuePanic adds ev to the open panic log, as is: the panic message and the goroutine traces after it,
// blank lines included, become one ERROR log. Output of another test or with an OutputType closes the block.
func (r *reporter) continuePanic(ev *testEvent) bool {
	if r.panicLog == nil {
		return false
	}
	// the identity check also guarantees the log was not handed to a batch that is being sent
	if ev.OutputType != "" || panicKey(ev) != r.panicTest || len(r.logs) == 0 ||
		r.logs[len(r.logs)-1] != r.panicLog {
		r.panicLog = nil
		return false
	}
	r.panicLog.Message = openapi.PtrString(r.panicLog.GetMessage() + ev.Output)
	return true
}

// logItemUUID returns the test the event belongs to, or the package's suite for package-level output.
// An empty result attaches the log to the launch itself.
func (r *reporter) logItemUUID(ev *testEvent) string {
	if ev.Test == "" {
		return r.suites[ev.Package]
	}
	return r.tests[r.getTestName(ev)]
}

func (r *reporter) flushLogs(force bool) {
	if len(r.logs) == 0 {
		return
	}
	if force || (len(r.logs) >= r.logsBatchSize) {
		batch := r.logs
		r.errGroup.Go(func() error {
			if _, err := r.client.SaveLogs(r.ctx, batch...); err != nil {
				slog.Error("unable to report logs", "error", err, "batch_length", len(batch))
				return err
			}
			return nil
		})
		r.logs = []*openapi.SaveLogRQ{}
	}
}

func (r *reporter) getTestName(ev *testEvent) string {
	return fmt.Sprintf("%s/%s", ev.Package, ev.Test)
}

func (r *reporter) startLaunch(startTime time.Time) error {
	rq := &openapi.StartLaunchRQ{
		Name:       r.launchName,
		StartTime:  startTime,
		Attributes: r.launchAttributes,
		Mode:       openapi.PtrString(string(r.mode)),
	}
	if r.description != "" {
		rq.Description = openapi.PtrString(r.description)
	}
	if r.rerun {
		rq.Rerun = openapi.PtrBool(true)
		if r.rerunOf != "" {
			rq.RerunOf = openapi.PtrString(r.rerunOf)
		}
	}
	launch, err := r.client.StartLaunch(r.ctx, rq)
	if err != nil {
		return err
	}
	// The id of the response is used for everything that follows, never rerunOf: for a rerun the
	// server answers with the UUID of the launch that is being rerun (ReportPortal 5.13.5+).
	id, err := entryID(launch)
	if err != nil {
		return err
	}
	r.launchUUID = id
	r.startAnalytics()
	return nil
}

// startAnalytics sends the usage event of the launch start in a goroutine, so that it never delays the
// reporting; receive waits for it before it returns. r.ctx cancels it, e.g. on Ctrl-C.
func (r *reporter) startAnalytics() {
	done := make(chan struct{})
	r.analyticsDone = done
	go func() {
		defer close(done)
		if err := sendLaunchStartEvent(r.ctx, agentName, r.agentVersion); err != nil {
			slog.Debug("the usage analytics event was not sent", "error", err)
		}
	}()
}

// waitAnalytics waits for the usage event started by startAnalytics, if any.
func (r *reporter) waitAnalytics() {
	if r.analyticsDone != nil {
		<-r.analyticsDone
	}
}

func (r *reporter) finishLaunch(
	ctx context.Context,
	status gorppkg.Status,
	endTime time.Time,
) error {
	rs, err := r.client.FinishLaunch(ctx, r.launchUUID, &openapi.FinishExecutionRQ{
		Status:  status.Ptr(),
		EndTime: endTime,
	})
	if err == nil && rs != nil {
		r.launchLink = rs.GetLink()
	}
	return err
}

func (r *reporter) finishTest(ev *testEvent, status gorppkg.Status) error {
	testName := r.getTestName(ev)
	testID := r.tests[testName]

	rq := &openapi.FinishTestItemRQ{
		EndTime:    ev.Time,
		Status:     status.Ptr(),
		LaunchUuid: r.launchUUID,
	}
	if status == gorppkg.Statuses.Skipped && !r.skippedIssue {
		rq.Issue = gorppkg.NotIssue()
	}
	return r.finishItemRQ(r.ctx, testID, rq)
}

// finishItem finishes a suite or a test. The item is not open anymore even if the request fails:
// it must not be retried as interrupted.
func (r *reporter) finishItem(
	ctx context.Context,
	id string,
	endTime time.Time,
	status gorppkg.Status,
) error {
	return r.finishItemRQ(ctx, id, &openapi.FinishTestItemRQ{
		EndTime:    endTime,
		Status:     status.Ptr(),
		LaunchUuid: r.launchUUID,
	})
}

func (r *reporter) finishItemRQ(
	ctx context.Context,
	id string,
	rq *openapi.FinishTestItemRQ,
) error {
	r.openItems = slices.DeleteFunc(r.openItems, func(open string) bool { return open == id })

	_, err := r.client.FinishTest(ctx, id, rq)

	return err
}

func (r *reporter) finish(ev *testEvent, status gorppkg.Status) error {
	if status == gorppkg.Statuses.Failed {
		r.failed = true
	}
	if ev.Test == "" {
		return r.finishSuite(ev, status)
	}
	return r.finishTest(ev, status)
}

func (r *reporter) finishSuite(ev *testEvent, status gorppkg.Status) error {
	suiteID, found := r.suites[ev.Package]
	if !found {
		// the package had no tests (or, for "skip", no test files), so no suite was started and
		// there is nothing to finish
		if !r.reportEmpty || status == gorppkg.Statuses.Skipped {
			return nil
		}
		return fmt.Errorf("unable to find suiteID for package: %s", ev.Package)
	}

	return r.finishItem(r.ctx, suiteID, ev.Time, status)
}

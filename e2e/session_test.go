//go:build e2e

package e2e

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

func sessionItem(name string, typ gorp.TestItemType, start time.Time) *openapi.StartTestItemRQ {
	return &openapi.StartTestItemRQ{
		Name:      name,
		StartTime: start,
		Type:      string(typ),
		HasStats:  openapi.PtrBool(true),
	}
}

func sessionFinish(status gorp.Status) *openapi.FinishTestItemRQ {
	return &openapi.FinishTestItemRQ{EndTime: time.Now(), Status: status.Ptr()}
}

func sessionLog(msg string) *openapi.SaveLogRQ {
	return &openapi.SaveLogRQ{
		Time:    time.Now(),
		Message: openapi.PtrString(msg),
		Level:   openapi.PtrString(gorp.LogLevelInfo),
	}
}

// A whole tree is queued without waiting for a single answer, the failed leaves are finished right
// before the launch (the slow path of the server): every item exists under its parent, none is left
// IN_PROGRESS, the logs are on their items.
func TestSession_TreeQueuedAtOnce(t *testing.T) {
	e := newEnv(t)
	name := uniqueName(t)
	start := time.Now()
	s := gorp.NewSession(e.reportingClient(t))

	l, err := s.StartLaunch(t.Context(), &openapi.StartLaunchRQ{Name: name, StartTime: start})
	require.NoError(t, err)
	suite := l.StartItem(nil, sessionItem("suite", gorp.TestItemTypes.Suite, start))
	for i := range 3 {
		test := l.StartItem(
			suite,
			sessionItem(fmt.Sprintf("test-%d", i), gorp.TestItemTypes.Test, start),
		)
		step := l.StartItem(
			test,
			sessionItem(fmt.Sprintf("step-%d", i), gorp.TestItemTypes.Step, start),
		)
		step.Log(sessionLog(fmt.Sprintf("log of step-%d", i)))
		status := gorp.Statuses.Passed
		if i == 2 {
			status = gorp.Statuses.Failed
			attachment := sessionLog("attachment of step-2")
			attachment.File = &openapi.File{Name: openapi.PtrString("step-2.txt")}
			step.Log(attachment, &gorp.ReaderMultipart{
				FileName:    "step-2.txt",
				ContentType: "text/plain",
				Reader:      strings.NewReader("content"),
			})
		}
		step.Finish(sessionFinish(status))
		test.Finish(sessionFinish(status))
	}
	suite.Finish(sessionFinish(gorp.Statuses.Failed))
	_, err = l.Finish(t.Context(), &openapi.FinishExecutionRQ{EndTime: time.Now()})
	require.NoError(t, err)

	launch := e.findLaunch(t, name, finished)
	assert.Equal(t, "FAILED", launch.GetStatus())
	items := e.finishedItems(t, launch.Id, 7)
	assert.Zero(t, items["suite"].Parent)
	for i := range 3 {
		test, step := items[fmt.Sprintf("test-%d", i)], items[fmt.Sprintf("step-%d", i)]
		assert.Equal(t, items["suite"].ID, test.Parent)
		assert.Equal(t, test.ID, step.Parent)
	}
	assert.Equal(t, "FAILED", items["step-2"].Status)
	assert.Equal(t, "PASSED", items["step-0"].Status)

	logs := e.logs(t, launch.Id, 4)
	onItem := map[string]int64{}
	for _, lg := range logs {
		onItem[lg.Message] = lg.ItemID
		if lg.Message == "attachment of step-2" {
			assert.True(t, lg.hasAttachment())
		}
	}
	for i := range 3 {
		assert.Equal(
			t,
			items[fmt.Sprintf("step-%d", i)].ID,
			onItem[fmt.Sprintf("log of step-%d", i)],
		)
	}
}

// A second session attaches to the launch of the first one, reports into it and closes: the launch
// stays IN_PROGRESS until its owner finishes it.
func TestSession_AttachFromSecondSession(t *testing.T) {
	e := newEnv(t)
	name := uniqueName(t)
	start := time.Now()
	owner := gorp.NewSession(e.reportingClient(t))
	l, err := owner.StartLaunch(t.Context(), &openapi.StartLaunchRQ{Name: name, StartTime: start})
	require.NoError(t, err)
	suite := l.StartItem(nil, sessionItem("suite", gorp.TestItemTypes.Suite, start))
	require.NoError(t, suite.Wait(t.Context()), "acknowledged before its UUID is given away")

	worker := gorp.NewSession(e.reportingClient(t))
	attached, err := worker.AttachLaunch(l.UUID())
	require.NoError(t, err)
	shared := attached.Item(suite.UUID())
	test := attached.StartItem(shared, sessionItem("from worker", gorp.TestItemTypes.Step, start))
	test.Log(sessionLog("log of the worker"))
	test.Finish(sessionFinish(gorp.Statuses.Passed))
	require.NoError(t, worker.Close(t.Context()))

	running := e.findLaunch(t, name, nil)
	items := e.items(t, running.Id, 2)
	assert.Equal(t, items["suite"].ID, items["from worker"].Parent)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var item testItem
		if assert.NoError(
			c,
			e.get(t.Context(), "item/"+strconv.FormatInt(items["from worker"].ID, 10), &item),
		) {
			assert.Equal(c, "PASSED", item.Status)
		}
	}, eventuallyTimeout, eventuallyTick)
	e.logs(t, running.Id, 1)
	assert.Equal(t, "IN_PROGRESS", running.GetStatus(), "the worker does not finish the launch")

	suite.Finish(sessionFinish(gorp.Statuses.Passed))
	_, err = l.Finish(t.Context(), &openapi.FinishExecutionRQ{EndTime: time.Now()})
	require.NoError(t, err)
	assert.Equal(t, "PASSED", e.findLaunch(t, name, finished).GetStatus())
}

// Abort finishes what is left open and stops the launch.
func TestSession_AbortStopsLaunch(t *testing.T) {
	e := newEnv(t)
	name := uniqueName(t)
	start := time.Now()
	s := gorp.NewSession(e.reportingClient(t))
	l, err := s.StartLaunch(t.Context(), &openapi.StartLaunchRQ{Name: name, StartTime: start})
	require.NoError(t, err)
	suite := l.StartItem(nil, sessionItem("suite", gorp.TestItemTypes.Suite, start))
	done := l.StartItem(suite, sessionItem("done", gorp.TestItemTypes.Step, start))
	done.Finish(sessionFinish(gorp.Statuses.Passed))
	test := l.StartItem(suite, sessionItem("running", gorp.TestItemTypes.Test, start))
	l.StartItem(test, sessionItem("running step", gorp.TestItemTypes.Step, start))
	require.NoError(t, s.Flush(t.Context()))

	require.NoError(t, l.Abort(t.Context(), gorp.Statuses.Stopped, time.Now()))

	launch := e.findLaunch(t, name, finished)
	assert.Equal(t, "STOPPED", launch.GetStatus())
	items := e.finishedItems(t, launch.Id, 4)
	assert.Equal(t, "PASSED", items["done"].Status)
	assert.Equal(t, "STOPPED", items["running step"].Status)
}

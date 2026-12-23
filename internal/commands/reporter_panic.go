package commands

import (
	"fmt"
	"regexp"
	"strings"

	gorppkg "github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// A panic or a runtime fatal error that ends the test binary ("panic: test timed out ..." too) is printed
// by the runtime with no OutputType, even in Go 1.27+: its first line, then the goroutine traces. The
// reporter sends all of it as one ERROR log on the test that test2json attributes it to (the parent test
// for a panic in a subtest; the package's suite, or the launch when no test has run, for TestMain).
//
// A test can print a line starting with "panic: " itself, so the lines are held until the block closes
// and become one ERROR log only if a goroutine trace ("goroutine N [...]:") followed. Otherwise they are
// sent as they would have been without the check. Limit: with GOTRACEBACK=none the runtime prints no
// trace, so such a panic stays INFO.

// crashPrefixes start the first line of a panic or of a fatal runtime error (concurrent map writes, ...).
var crashPrefixes = []string{"panic: ", "fatal error: "}

var goroutineHeader = regexp.MustCompile(`^goroutine \d+ \[`)

// maxPanicLogSize caps the message of a panic log; the rest of the output is counted and left out. The
// server has no documented limit for a log message yet (no server fact), 1 MiB keeps a request reasonable.
const maxPanicLogSize = 1 << 20

// panicBlock is the output that started with a crash line, while it lasts.
type panicBlock struct {
	first *testEvent
	key   string
	// trace is set once a goroutine trace followed: the block is a crash and held is no longer needed
	trace bool
	// held are the events of the block while it is not known to be a crash, heldSize their output's size
	held     []*testEvent
	heldSize int
	msg      strings.Builder
	omitted  int
}

func startsPanic(ev *testEvent) bool {
	if ev.OutputType != "" {
		return false
	}
	for _, p := range crashPrefixes {
		// a t.Log line is indented with its file and line, so it never matches
		if strings.HasPrefix(ev.Output, p) {
			return true
		}
	}
	return false
}

func panicKey(ev *testEvent) string {
	return ev.Package + "\x00" + ev.Test
}

// holdPanic takes ev into the open panic block, or opens one. It returns false when ev is to be logged
// as usual; an open block that ev does not continue is closed first.
func (r *reporter) holdPanic(ev *testEvent) bool {
	if r.panic != nil {
		if ev.OutputType == "" && panicKey(ev) == r.panic.key {
			r.addToPanic(ev)
			return true
		}
		r.closePanic()
	}
	if !startsPanic(ev) {
		return false
	}
	r.panic = &panicBlock{first: ev, key: panicKey(ev)}
	r.addToPanic(ev)
	return true
}

func (r *reporter) addToPanic(ev *testEvent) {
	b := r.panic
	if b.msg.Len()+len(ev.Output) > maxPanicLogSize {
		b.omitted += len(ev.Output)
	} else {
		b.msg.WriteString(ev.Output)
	}
	if b.trace {
		return
	}
	if goroutineHeader.MatchString(ev.Output) {
		b.trace, b.held = true, nil
		return
	}
	b.held = append(b.held, ev)
	b.heldSize += len(ev.Output)
	if b.heldSize > maxPanicLogSize {
		// too much output without a trace to be a crash report
		r.closePanic()
	}
}

// closePanic sends the open panic block, if any: one ERROR log when a goroutine trace followed, else
// the held lines as usual.
func (r *reporter) closePanic() {
	b := r.panic
	if b == nil {
		return
	}
	r.panic = nil
	if !b.trace {
		for _, ev := range b.held {
			r.logOutput(ev)
		}
		return
	}
	if b.omitted > 0 {
		fmt.Fprintf(&b.msg, "... [%d bytes of the output omitted]\n", b.omitted)
	}
	rq := &openapi.SaveLogRQ{
		LaunchUuid: r.launchUUID,
		Level:      openapi.PtrString(gorppkg.LogLevelError),
		Time:       b.first.Time,
		Message:    openapi.PtrString(b.msg.String()),
	}
	if itemUUID := r.logItemUUID(b.first); itemUUID != "" {
		rq.ItemUuid = openapi.PtrString(itemUUID)
	}
	// the log before the block goes first
	r.releasePendingLog()
	r.addLog(rq)
}

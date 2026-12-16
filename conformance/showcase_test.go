//go:build conformance

// Package conformance holds the showcase tests of the rp-skills rp-reporter-build skill (spec 0.2.1)
// for `go test` reported through `gorp report test2json`. Many of them fail, panic, time out or wait
// to be interrupted on purpose, so every file carries the `conformance` build tag: `go test ./...` and
// CI never compile or run them. Run them with conformance/run.sh (or `task conformance`), which runs
// every scenario in its own `go test` invocation with the flags it needs; see conformance/README.md.
package conformance

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// Scenario "passed": one test logs "showcase: passed" at level info and passes.
func TestPassed(t *testing.T) {
	t.Log("showcase: passed")
}

// Scenario "failed": one test logs "showcase: before failure" at level info, then fails an assertion
// whose message is "showcase: expected 1, got 2".
func TestFailed(t *testing.T) {
	t.Log("showcase: before failure")
	if got := 2; got != 1 {
		t.Errorf("showcase: expected %d, got %d", 1, got)
	}
}

// Scenario "skipped": one test skips itself at run time with the reason "showcase: skipped on purpose".
func TestSkipped(t *testing.T) {
	t.Skip("showcase: skipped on purpose")
}

// Scenario "panic": one test logs "showcase: before the error", then panics with
// "showcase: unexpected error".
func TestPanic(t *testing.T) {
	t.Log("showcase: before the error")
	panic("showcase: unexpected error")
}

// Scenario "timeout": run.sh runs it alone with `go test -timeout 1s`, the only timeout go test has.
func TestTimeout(t *testing.T) {
	t.Log("showcase: waiting for the timeout")
	time.Sleep(30 * time.Second)
}

// Scenario "parametrized": go test has no parameters; a table test with subtests named "key=value" is
// the closest, and gorp may report the pair as a parameter of the subtest.
func TestParametrized(t *testing.T) {
	for _, word := range []string{"alpha", "beta"} {
		t.Run("word="+word, func(t *testing.T) {
			t.Log("showcase: parametrized")
		})
	}
}

// Scenario "interrupted", first test: it completes before the run is interrupted.
func TestCompleted(t *testing.T) {
	t.Log("showcase: completed")
}

// Scenario "interrupted", second test: it writes its process ID to the marker file named by
// SHOWCASE_MARKER just before it sleeps; run.sh then sends SIGINT to that process.
func TestInterrupted(t *testing.T) {
	t.Log("showcase: waiting to be stopped")
	if marker := os.Getenv("SHOWCASE_MARKER"); marker != "" {
		if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatalf("writing the marker: %v", err)
		}
	}
	time.Sleep(60 * time.Second)
}

// Scenario "long-names": the name is "long name" followed by x, 2000 characters in all.
func TestLongNamexxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx(
	t *testing.T,
) {
	t.Log("showcase: long name")
}

// Scenario "many-attributes": run.sh gives the 300 launch attributes with --attr.
func TestManyAttributes(t *testing.T) {
	t.Log("showcase: many attributes")
}

// Scenario "unicode": the name, the log and the failure message are sent unchanged.
func TestUnicode_café_проверка_名前(t *testing.T) {
	t.Log("showcase: Привет, мир! 你好，世界, café")
	t.Errorf("showcase: ожидалось 1, получено 2 — 期待 🚀")
}

// Scenarios "retry-then-pass", "nested-steps", "hook-failure" and "attachments" have no go test
// counterpart: showcase.json skips them, with the reasons.

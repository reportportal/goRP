//go:build conformance

// Package conformance holds the showcase tests of the rp-reporter-build skill for `go test` reported
// through `gorp report test2json`. Some of them fail or skip on purpose, so every file carries the
// `conformance` build tag: `go test ./...` and CI never compile or run them. Run them with
// conformance/run.sh (or `task conformance`), see conformance/README.md.
package conformance

import "testing"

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

// Scenario "retry-then-pass" needs retries, which go test doesn't have: showcase.json lists it under
// "skip" and run.sh doesn't run it.
func TestRetryThenPass(t *testing.T) {
	t.Skip("go test has no retries")
}

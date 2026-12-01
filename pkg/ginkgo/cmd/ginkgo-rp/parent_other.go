//go:build !windows && !linux && !darwin

package main

import "errors"

// readParent is not implemented here. canBeResumed takes the wrapper's own parent from getppid,
// so Ctrl-Z works when that parent is the job-control shell; when the walk has to go higher
// (a non-interactive sh -c in between), it answers false and Ctrl-Z is left alone.
func readParent(int) (int, error) { return 0, errors.New("reading a parent pid is not supported") }

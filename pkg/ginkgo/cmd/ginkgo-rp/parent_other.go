//go:build !windows && !linux && !darwin

package main

import "errors"

// readParent is not implemented here, so canBeResumed answers false and Ctrl-Z is left alone.
func readParent(int) (int, error) { return 0, errors.New("reading a parent pid is not supported") }

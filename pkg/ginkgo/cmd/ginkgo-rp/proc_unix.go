//go:build !windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// isolate puts ginkgo in its own process group, so a terminal Ctrl-C reaches it only
// through the wrapper. Otherwise it would get the signal twice (terminal + our forward),
// and Ginkgo treats a second interrupt as "abort without cleanup".
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalCode(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

// forwardSignal delivers sig to ginkgo's whole process group, exactly as a terminal
// Ctrl-C would. Signaling only the ginkgo CLI is not enough: the test processes must
// receive it too, or the running spec is never interrupted.
func forwardSignal(cmd *exec.Cmd, sig os.Signal) {
	if sig == syscall.SIGHUP {
		sig = syscall.SIGTERM // Ginkgo shuts down gracefully on SIGTERM, but not on SIGHUP
	}
	if s, ok := sig.(syscall.Signal); ok {
		if syscall.Kill(-cmd.Process.Pid, s) == nil {
			return
		}
	}
	_ = cmd.Process.Signal(sig)
}

// killGroup force-kills ginkgo and every process in its group (the second signal).
func killGroup(cmd *exec.Cmd) {
	if syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) != nil {
		_ = cmd.Process.Kill()
	}
}

// stopSelf stops the wrapper, so the shell shows the job as Stopped. It uses SIGSTOP, which
// cannot be caught or ignored: a Go program that has caught SIGTSTP does not get the default
// "stop" action back by re-sending it to itself. A variable so tests can observe the call
// instead of stopping the test binary.
var stopSelf = func() {
	_ = syscall.Kill(syscall.Getpid(), syscall.SIGSTOP)
}

// Hooks, so tests can make the check below answer for any situation.
var (
	getpid   = os.Getpid
	getppid  = os.Getppid
	getpgid  = unix.Getpgid
	parentOf = readParent
	getsid   = unix.Getsid
)

// maxAncestors bounds the walk in canBeResumed.
const maxAncestors = 64

// canBeResumed reports whether a shell with job control can resume the wrapper after it has
// stopped (the SIGCONT of `fg` or `bg`). Where nothing can, stopping would freeze the run
// for good, and the kernel itself discards Ctrl-Z for such an orphaned process group.
//
// The kernel's rule: a group can be resumed only if some member has a parent in the same
// session but in another process group. That is a job-control shell. This walks up from the
// wrapper while the ancestors share its process group (a non-interactive `sh -c` does), and
// looks at the first ancestor outside it: if it is in the wrapper's session it is that shell.
// A parent of 0 (outside the PID namespace: `docker exec -it`), another session
// (`ssh -t host ginkgo-rp`, a CI pty) or a pid that cannot be read means nothing can resume.
// The wrapper's own parent comes from getppid, so the common case (an interactive shell is the
// direct parent) needs no /proc or sysctl lookup and works on every Unix.
func canBeResumed() bool {
	pgrp, err := getpgid(0)
	if err != nil {
		return false
	}
	sid, err := getsid(0)
	if err != nil {
		return false
	}
	self := getpid()
	pid := self
	for range maxAncestors {
		ppid, err := getppid(), error(nil)
		if pid != self {
			ppid, err = parentOf(pid)
		}
		if err != nil || ppid <= 0 {
			return false
		}
		pg, err := getpgid(ppid)
		if err != nil {
			return false
		}
		if pg != pgrp {
			s, err := getsid(ppid)
			return err == nil && s == sid
		}
		pid = ppid
	}
	return false
}

// watchJobControl keeps the terminal's job control working from ginkgo's start until the
// wrapper ends (after ginkgo has exited, nothing is sent to its group any more, but the wrapper
// still stops itself, so Ctrl-Z works during finalization too). Ginkgo is in
// its own process group (see isolate), so the terminal's Ctrl-Z reaches only the wrapper:
// without this, the wrapper would stop while ginkgo and the tests carried on in the
// background, and `fg`/`bg` would resume nothing. Instead, Ctrl-Z is passed on to ginkgo's
// group, the wrapper stops itself, and the SIGCONT of `fg`/`bg` is passed on as well.
// Where the wrapper cannot be resumed (see canBeResumed) Ctrl-Z is left alone.
// Once ginkgo has exited and been reaped, call ginkgoExited: its group id may then belong to
// an unrelated group, so nothing is sent there any more (the wrapper itself still stops).
// The returned stop function stops watching.
func watchJobControl(cmd *exec.Cmd) (ginkgoExited, stop func()) {
	var exited atomic.Bool
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGTSTP, syscall.SIGCONT)
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case sig := <-ch:
				switch sig {
				case syscall.SIGTSTP:
					if !canBeResumed() {
						continue
					}
					if !exited.Load() {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTSTP)
					}
					stopSelf()
				case syscall.SIGCONT:
					if !exited.Load() {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGCONT)
					}
				}
			}
		}
	}()
	return func() { exited.Store(true) }, func() {
		close(quit)
		<-done
		signal.Stop(ch)
	}
}

//go:build darwin

package main

import "golang.org/x/sys/unix"

// readParent returns the parent pid of pid.
func readParent(pid int) (int, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return int(kp.Eproc.Ppid), nil
}

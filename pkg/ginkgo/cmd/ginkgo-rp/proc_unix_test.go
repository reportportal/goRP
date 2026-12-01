//go:build !windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// procState is the state letter of a process ("T" means stopped, "gone" means no such
// process). It reads /proc where there is one, and uses ps elsewhere: busybox ps has no -o stat.
func procState(t *testing.T, pid int) string {
	t.Helper()
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		s := string(data)
		if i := strings.LastIndexByte(s, ')'); i >= 0 {
			if f := strings.Fields(s[i+1:]); len(f) > 0 {
				return f[0]
			}
		}
		return "gone"
	} else if _, statErr := os.Stat("/proc/self/stat"); statErr == nil {
		return "gone" // /proc exists, this pid does not
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "gone"
	}
	return strings.TrimSpace(string(out))
}

func waitForState(t *testing.T, pid int, want func(string) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if want(procState(t, pid)) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: process state is %q", what, procState(t, pid))
}

// ginkgo runs in its own process group, so the terminal's Ctrl-Z (SIGTSTP) reaches only the
// wrapper. Job control must still work: the stop is passed on to ginkgo's group, the wrapper
// stops itself, and the continue of fg/bg is passed on too.
func TestWatchJobControlPassesStopAndContinueToGinkgosGroup(t *testing.T) {
	cmd := exec.Command("sleep", "120") // stands in for ginkgo
	isolate(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	fakeProcesses(t, resumableTable)
	stopped := make(chan struct{}, 4)
	old := stopSelf
	stopSelf = func() { stopped <- struct{}{} } // do not stop the test binary
	t.Cleanup(func() { stopSelf = old })

	_, stop := watchJobControl(cmd)
	defer stop()

	isStopped := func(s string) bool { return strings.HasPrefix(s, "T") }
	isRunning := func(s string) bool { return s != "gone" && !strings.HasPrefix(s, "T") }
	waitForState(t, cmd.Process.Pid, isRunning, "before Ctrl-Z")

	_ = syscall.Kill(os.Getpid(), syscall.SIGTSTP) // the terminal's Ctrl-Z
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the wrapper did not stop itself on SIGTSTP")
	}
	waitForState(t, cmd.Process.Pid, isStopped, "after Ctrl-Z: ginkgo's group must be stopped")

	_ = syscall.Kill(os.Getpid(), syscall.SIGCONT) // fg or bg
	waitForState(t, cmd.Process.Pid, isRunning, "after fg/bg: ginkgo's group must run again")

	// And it can be suspended again.
	_ = syscall.Kill(os.Getpid(), syscall.SIGTSTP)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the second Ctrl-Z was not handled")
	}
	waitForState(t, cmd.Process.Pid, isStopped, "after the second Ctrl-Z")
}

// proc is one entry of a fake process table: parent, process group, session.
type proc struct{ ppid, pgid, sid int }

// fakeProcesses makes canBeResumed see the given process table, with the wrapper as pid 500.
func fakeProcesses(t *testing.T, table map[int]proc) {
	t.Helper()
	fakeProcessesAs(t, 500, table)
}

// fakeProcessesAs is fakeProcesses with the wrapper as pid self.
func fakeProcessesAs(t *testing.T, self int, table map[int]proc) {
	t.Helper()
	oldPid, oldPpid, oldParent, oldPgid, oldSid := getpid, getppid, parentOf, getpgid, getsid
	t.Cleanup(func() {
		getpid, getppid, parentOf, getpgid, getsid = oldPid, oldPpid, oldParent, oldPgid, oldSid
	})
	look := func(pid int) (proc, error) {
		if pid == 0 {
			pid = self
		}
		if p, ok := table[pid]; ok {
			return p, nil
		}
		return proc{}, errors.New("no such process")
	}
	getpid = func() int { return self }
	getppid = func() int { p, _ := look(self); return p.ppid }
	parentOf = func(pid int) (int, error) { p, err := look(pid); return p.ppid, err }
	getpgid = func(pid int) (int, error) { p, err := look(pid); return p.pgid, err }
	getsid = func(pid int) (int, error) { p, err := look(pid); return p.sid, err }
}

// resumableTable is a process table where a job-control shell (400) sits above the wrapper.
var resumableTable = map[int]proc{500: {400, 500, 300}, 400: {200, 400, 300}}

func TestCanBeResumed(t *testing.T) {
	// The wrapper (500) is always in process group 500 of session 300, unless said otherwise.
	tests := []struct {
		name  string
		table map[int]proc
		want  bool
	}{
		{"started from a job-control shell", map[int]proc{
			500: {400, 500, 300}, 400: {200, 400, 300},
		}, true},
		{
			"parent in the same process group, shell with job control above it (sh -c a; b)",
			map[int]proc{
				500: {450, 450, 300}, 450: {400, 450, 300}, 400: {200, 400, 300},
			},
			true,
		},
		{
			"parent in the same process group, nothing above in the session (ssh -t host 'cd p && ginkgo-rp')",
			map[int]proc{
				500: {450, 450, 300}, 450: {200, 450, 300}, 200: {1, 200, 100},
			},
			false,
		},
		{
			"parent is the group's own leader whose parent is in another session (ssh -t host ginkgo-rp)",
			map[int]proc{
				500: {200, 500, 300}, 200: {1, 200, 100},
			},
			false,
		},
		{"parent outside the PID namespace (docker exec -it, ppid 0)", map[int]proc{
			500: {0, 500, 300},
		}, false},
		{"interactive bash is the container's init (docker run -it img bash)", map[int]proc{
			500: {1, 500, 1}, 1: {0, 1, 1},
		}, true},
		{"the parent cannot be read", map[int]proc{500: {400, 500, 300}}, false},
		{"the walk ends at a process with no parent", map[int]proc{
			500: {450, 450, 300}, 450: {0, 450, 300},
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeProcesses(t, tt.table)
			if got := canBeResumed(); got != tt.want {
				t.Errorf("canBeResumed() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The wrapper as the container's own init (docker run -it img ginkgo-rp): its parent is 0.
func TestCanBeResumedAsContainerInit(t *testing.T) {
	fakeProcessesAs(t, 1, map[int]proc{1: {0, 1, 1}})
	if canBeResumed() {
		t.Error("canBeResumed() = true for the container's init, want false")
	}
}

// Where no parent lookup exists (the other BSDs), the wrapper's own parent still comes from
// getppid: a job-control shell as the direct parent is found, anything higher is not.
func TestCanBeResumedWithoutParentLookup(t *testing.T) {
	tests := []struct {
		name  string
		table map[int]proc
		want  bool
	}{
		{"the job-control shell is the direct parent", map[int]proc{
			500: {400, 500, 300}, 400: {200, 400, 300},
		}, true},
		{"a non-interactive sh -c in between", map[int]proc{
			500: {450, 450, 300}, 450: {400, 450, 300}, 400: {200, 400, 300},
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeProcesses(t, tt.table)
			parentOf = func(int) (int, error) { return 0, errors.New("not supported") }
			if got := canBeResumed(); got != tt.want {
				t.Errorf("canBeResumed() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestJobControlHelperProcess is not a test: the tests below run it as a separate process.
// It plays the wrapper, with the real stopSelf, and a long-running child as ginkgo.
func TestJobControlHelperProcess(t *testing.T) {
	mode := os.Getenv("GINKGO_RP_JOBCONTROL_HELPER")
	if mode == "" {
		t.Skip("helper process for the job-control tests")
	}
	if mode == "resumable" {
		// Pretend a job-control shell is above the wrapper; the stop itself stays real.
		fakeProcesses(t, resumableTable)
	} // "real": the real process tree decides
	cmd := exec.Command("sleep", "120")
	isolate(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	_, stop := watchJobControl(cmd)
	defer stop()
	fmt.Printf("ready sleep=%d\n", cmd.Process.Pid)
	select {} // until the test kills this process
}

// startJobControlHelper starts the helper process, in the test's own session or a new one
// (as under ssh -t or a CI terminal, where the wrapper's parent is in another session).
func startJobControlHelper(t *testing.T, newSession bool) (helper, child int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestJobControlHelperProcess$")
	mode := "resumable"
	if newSession {
		mode = "real"
	}
	cmd.Env = append(os.Environ(), "GINKGO_RP_JOBCONTROL_HELPER="+mode)
	if newSession {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		if child > 0 {
			_ = syscall.Kill(-child, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	})
	lines := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "ready ") {
				lines <- sc.Text()
				return
			}
		}
		close(lines)
	}()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("the helper process exited before it was ready")
		}
		if _, err := fmt.Sscanf(line, "ready sleep=%d", &child); err != nil {
			t.Fatalf("unexpected helper output %q: %v", line, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the helper process was not ready in time")
	}
	return cmd.Process.Pid, child
}

// With a job-control shell above it, the real wrapper logic must really stop itself and its
// child group on Ctrl-Z (SIGTSTP), and run again on SIGCONT.
func TestJobControlReallyStopsAndResumes(t *testing.T) {
	helper, child := startJobControlHelper(t, false)
	isStopped := func(s string) bool { return strings.HasPrefix(s, "T") }
	isRunning := func(s string) bool { return s != "gone" && !strings.HasPrefix(s, "T") }
	waitForState(t, helper, isRunning, "helper before Ctrl-Z")

	_ = syscall.Kill(helper, syscall.SIGTSTP) // what the terminal sends the wrapper
	waitForState(t, helper, isStopped, "after Ctrl-Z the wrapper itself must be stopped")
	waitForState(t, child, isStopped, "after Ctrl-Z ginkgo's group must be stopped")

	_ = syscall.Kill(helper, syscall.SIGCONT) // fg or bg
	waitForState(t, helper, isRunning, "after fg/bg the wrapper must run again")
	waitForState(t, child, isRunning, "after fg/bg ginkgo's group must run again")
}

// With nothing able to resume it (here: the parent is in another session, as under ssh -t or
// a CI terminal), Ctrl-Z must change nothing. Stopping would freeze the run for good.
func TestJobControlDoesNothingWhereNothingCanResume(t *testing.T) {
	helper, child := startJobControlHelper(t, true)
	isRunning := func(s string) bool { return s != "gone" && !strings.HasPrefix(s, "T") }
	waitForState(t, helper, isRunning, "helper before Ctrl-Z")

	_ = syscall.Kill(helper, syscall.SIGTSTP)
	time.Sleep(2 * time.Second) // long enough for a wrong stop to show
	if s := procState(t, helper); !isRunning(s) {
		t.Errorf("the wrapper stopped (state %q) although nothing could resume it", s)
	}
	if s := procState(t, child); !isRunning(s) {
		t.Errorf("ginkgo's group stopped (state %q) although nothing could resume it", s)
	}
}

// After ginkgo has exited, Ctrl-Z must still stop the wrapper (the run is being finalized), but
// nothing may be sent to ginkgo's old group id: it may belong to an unrelated group by now.
// A live group stands in for that reused id.
func TestJobControlAfterGinkgoExitedStopsOnlyTheWrapper(t *testing.T) {
	cmd := exec.Command("sleep", "120")
	isolate(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	fakeProcesses(t, resumableTable)
	stopped := make(chan struct{}, 2)
	old := stopSelf
	stopSelf = func() { stopped <- struct{}{} }
	t.Cleanup(func() { stopSelf = old })

	ginkgoExited, stop := watchJobControl(cmd)
	defer stop()
	ginkgoExited()
	_ = syscall.Kill(os.Getpid(), syscall.SIGTSTP)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Ctrl-Z was ignored after ginkgo had exited")
	}
	time.Sleep(time.Second) // long enough for a wrong forward to show
	if s := procState(t, cmd.Process.Pid); strings.HasPrefix(s, "T") {
		t.Fatalf("SIGTSTP was forwarded to ginkgo's old group (state %q)", s)
	}
	// Stop the stand-in group ourselves: a SIGCONT forwarded by mistake would resume it.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGSTOP)
	waitForState(
		t,
		cmd.Process.Pid,
		func(s string) bool { return strings.HasPrefix(s, "T") },
		"stand-in stopped",
	)
	_ = syscall.Kill(os.Getpid(), syscall.SIGCONT)
	time.Sleep(time.Second) // long enough for a wrong forward to show
	if s := procState(t, cmd.Process.Pid); !strings.HasPrefix(s, "T") {
		t.Errorf("SIGCONT was forwarded to ginkgo's old group (state %q)", s)
	}
}

// The real parent lookup agrees with the kernel, and says so for a child too.
func TestReadParent(t *testing.T) {
	if _, err := readParent(
		os.Getpid(),
	); err != nil && runtime.GOOS != "linux" &&
		runtime.GOOS != "darwin" {
		t.Skip("reading a parent pid is not supported on " + runtime.GOOS)
	}
	got, err := readParent(os.Getpid())
	if err != nil || got != os.Getppid() {
		t.Fatalf("readParent(self) = %d, %v; want %d", got, err, os.Getppid())
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if got, err := readParent(cmd.Process.Pid); err != nil || got != os.Getpid() {
		t.Fatalf("readParent(child) = %d, %v; want %d", got, err, os.Getpid())
	}
	if _, err := readParent(1 << 22); err == nil {
		t.Fatal("readParent of a missing pid returned no error")
	}
}

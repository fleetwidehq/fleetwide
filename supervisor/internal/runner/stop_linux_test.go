//go:build linux

package runner

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/imagecfg"
)

// The supervisor is PID 1 in its container, so orphans come to it. The test
// binary is not: make it the subreaper for the same effect.
func subreaper(t *testing.T) {
	t.Helper()
	const prSetChildSubreaper = 36
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		t.Skipf("cannot become a subreaper: %v", errno)
	}
}

// A shell-form command: the shell dies of the stop signal at once and the
// program it started would live on, holding its ports and files.
func TestStopLeavesNothingBehind(t *testing.T) {
	subreaper(t)
	p, err := Start(imagecfg.Runtime{Cmd: []string{"/bin/sh", "-c", "sleep 300 & sleep 300 & wait"}}, Options{Root: "/", Log: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if !p.group {
		t.Skip("stdin is a terminal: the application shares this process's group")
	}
	time.Sleep(300 * time.Millisecond)
	pgid := p.Pid()
	t0 := time.Now()
	if _, err := p.Stop(syscall.SIGTERM, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(t0); took > 5*time.Second {
		t.Fatalf("stop took %s: processes that end on the first signal should not use the timeout", took)
	}
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Fatalf("processes of the application are still there after stop: %v", err)
	}
}

// What ignores the stop signal is killed when the time is up.
func TestStopKillsWhatIgnoresTheSignal(t *testing.T) {
	subreaper(t)
	p, err := Start(imagecfg.Runtime{Cmd: []string{"/bin/sh", "-c", "trap '' TERM; (trap '' TERM; sleep 300) & sleep 300"}}, Options{Root: "/", Log: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if !p.group {
		t.Skip("stdin is a terminal")
	}
	time.Sleep(300 * time.Millisecond)
	pgid := p.Pid()
	if _, err := p.Stop(syscall.SIGTERM, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Fatalf("still running after the kill: %v", err)
	}
}

// While the application runs, the reaper collects every child. A check's
// command must still get its own exit status and output, every time.
func TestOutputWhileTheReaperRuns(t *testing.T) {
	p, err := Start(imagecfg.Runtime{Cmd: []string{"/bin/sleep", "300"}}, Options{Root: "/", Log: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(syscall.SIGTERM, 5*time.Second)
	for i := 0; i < 200; i++ {
		out, err := Output(exec.Command("/bin/sh", "-c", "echo ok"))
		if err != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Fatalf("run %d: a command that succeeded was reported as %v (%q)", i, err, out)
		}
		out, err = Output(exec.Command("/bin/sh", "-c", "echo no; exit 3"))
		if err == nil || !strings.Contains(err.Error(), "exit status 3") || strings.TrimSpace(string(out)) != "no" {
			t.Fatalf("run %d: exit status 3 was reported as %v (%q)", i, err, out)
		}
	}
}

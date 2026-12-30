package runner

import (
	"syscall"
	"testing"
)

func TestStopSignal(t *testing.T) {
	for spec, want := range map[string]syscall.Signal{
		"": syscall.SIGTERM, "SIGTERM": syscall.SIGTERM, "sigquit": syscall.SIGQUIT, "INT": syscall.SIGINT, "9": syscall.SIGKILL,
		"SIGRTMIN+3": syscall.Signal(37), "RTMIN": syscall.Signal(34), "SIGUSR1": syscall.Signal(10), "nonsense": syscall.SIGTERM, "SIGRTMIN+99": syscall.SIGTERM, "0": syscall.SIGTERM,
	} {
		if got := StopSignal(spec); got != want {
			t.Errorf("StopSignal(%q) = %d, want %d", spec, got, want)
		}
	}
}

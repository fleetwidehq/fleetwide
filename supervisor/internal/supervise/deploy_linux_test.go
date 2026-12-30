//go:build linux

package supervise

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/health"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/imagecfg"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/manifest"
)

// sleeper execs sleep in place of the shell, so stopping the process leaves
// no orphan holding the test's stdout open.
func sleeper() imagecfg.Runtime {
	return imagecfg.Runtime{Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "exec sleep 60"}}
}

func newTestSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	s := New(Options{Log: func(string, ...any) {}})
	t.Cleanup(s.stopCurrent)
	return s
}

// The gap hook runs with the old application gone and the new one not yet
// started.
func TestDeployRunsBetweenWhileNothingIsRunning(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	first := s.Snapshot().PID
	if first == 0 || !s.AppRunning() {
		t.Fatalf("the first release should be running: pid=%d", first)
	}

	called := 0
	runningDuringHook := true
	if err := s.Deploy(sleeper(), manifest.Defaults(), func() {
		called++
		runningDuringHook = s.AppRunning()
	}); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if called != 1 {
		t.Fatalf("between ran %d times, want once", called)
	}
	if runningDuringHook {
		t.Fatal("between ran while the old application was still up")
	}
	second := s.Snapshot().PID
	if second == 0 || second == first || !s.AppRunning() {
		t.Fatalf("the new release should be running afterwards: %d → %d", first, second)
	}
}

// A first deployment has nothing to clean up, and a nil hook must not panic.
func TestDeployWithoutBetween(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if !s.AppRunning() {
		t.Fatal("the application should be running")
	}
}

// With the filesystem work inside the gap, a failed prepare must leave the
// container in a state recovery can reason about: nothing running, nothing
// started, and the supervisor still describing the old release.
func TestDeployWithFailedPrepareStartsNothing(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	oldMan := s.Manifest()
	boom := errors.New("commit failed: no space left on device")
	sw, err := s.DeployWith(func() (Prepared, error) { return Prepared{}, boom })
	var pe *PrepareError
	if !errors.As(err, &pe) || !errors.Is(err, boom) {
		t.Fatalf("want a PrepareError wrapping the cause, got %v", err)
	}
	if s.AppRunning() {
		t.Fatal("nothing may be started after a failed prepare")
	}
	if s.Manifest() != oldMan {
		t.Fatal("the supervisor must still describe the old release")
	}
	if sw.StopMS < 0 || sw.StartMS != 0 {
		t.Fatalf("timings: %+v (nothing was started, so StartMS must be 0)", sw)
	}
}

// The swap timings are what the console will show as downtime; the prepare
// phase has to be measured around the hook alone.
func TestSwapTimingsAreRecorded(t *testing.T) {
	s := newTestSupervisor(t)
	sw, err := s.DeployWith(func() (Prepared, error) {
		time.Sleep(200 * time.Millisecond)
		return Prepared{Runtime: sleeper(), Manifest: manifest.Defaults()}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if sw.PrepareMS < 180 {
		t.Fatalf("PrepareMS = %d, want ≥ 180 for a 200ms hook", sw.PrepareMS)
	}
	if !s.AppRunning() {
		t.Fatal("the prepared release should be running")
	}
}

// Park leaves nothing running; Resume starts the same release again.
func TestResumeAfterPark(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	first := s.Snapshot().PID
	s.Park("test")
	if s.AppRunning() || s.Snapshot().PID != 0 {
		t.Fatal("nothing should run while parked")
	}
	if err := s.Resume(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	second := s.Snapshot().PID
	if !s.AppRunning() || second == 0 || second == first {
		t.Fatalf("the release should be running again: %d → %d", first, second)
	}
	if err := s.Resume(); err != nil || s.Snapshot().PID != second {
		t.Fatalf("resume while running must change nothing: %v", err)
	}
}

// With no release there is nothing to resume.
func TestResumeWithoutRelease(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Resume(); err == nil {
		t.Fatal("resume with no release should fail")
	}
}

// A restart requested while a deploy holds the gap waits for it, so the old
// release is never started over a half-written filesystem and only one
// application runs afterwards.
func TestRestartWaitsForDeploy(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	inGap := make(chan struct{})
	release := make(chan struct{})
	deployed := make(chan error, 1)
	go func() {
		_, err := s.DeployWith(func() (Prepared, error) {
			close(inGap)
			<-release
			return Prepared{Runtime: sleeper(), Manifest: manifest.Defaults()}, nil
		})
		deployed <- err
	}()
	<-inGap
	restarted := make(chan error, 1)
	go func() { restarted <- s.Restart("test") }()
	select {
	case err := <-restarted:
		t.Fatalf("restart returned inside the gap: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if s.AppRunning() {
		t.Fatal("an application was started inside the gap")
	}
	close(release)
	if err := <-deployed; err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if err := <-restarted; err != nil {
		t.Fatalf("restart after the deploy: %v", err)
	}
	if !s.AppRunning() {
		t.Fatal("the application should be running")
	}
}

// A parked application is not started by a restart request.
func TestRestartWhileParkedStartsNothing(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	s.Park("test")
	if err := s.Restart("test"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("restart while parked: %v, want ErrNotRunning", err)
	}
	if s.AppRunning() {
		t.Fatal("restart started a parked application")
	}
	if err := s.Resume(); err != nil || !s.AppRunning() {
		t.Fatalf("resume: %v, running=%v", err, s.AppRunning())
	}
}

// An unhealthy restart acts only on the process the monitor judged, and
// stands aside while another operation holds the application.
func TestRestartUnhealthyStandsAside(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	s.mu.Lock()
	old := s.proc
	s.mu.Unlock()
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	pid := s.Snapshot().PID
	man := manifest.Defaults()
	man.Health.RestartBackoff = 0
	if err := s.restartUnhealthy(old, health.State{}, man); err != nil {
		t.Fatalf("restartUnhealthy: %v", err)
	}
	if got := s.Snapshot().PID; got != pid {
		t.Fatalf("a replaced process was restarted: pid %d → %d", pid, got)
	}
	s.op.Lock()
	s.mu.Lock()
	cur := s.proc
	s.mu.Unlock()
	err := s.restartUnhealthy(cur, health.State{}, man)
	s.op.Unlock()
	if err != nil || s.Snapshot().PID != pid {
		t.Fatalf("restarted while another operation held the application: err=%v pid=%d", err, s.Snapshot().PID)
	}
}

// Restarts asked for from outside do not spend the health restart budget,
// and a deploy gives it back.
func TestRestartBudgetCountsHealthRestartsOnly(t *testing.T) {
	s := newTestSupervisor(t)
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := s.Restart("test"); err != nil {
			t.Fatalf("restart %d: %v", i, err)
		}
	}
	if s.healthRestarts != 0 || s.Snapshot().Restarts != 3 {
		t.Fatalf("after three requested restarts: health=%d reported=%d", s.healthRestarts, s.Snapshot().Restarts)
	}
	man := manifest.Defaults()
	man.Health.RestartBackoff = 0
	s.mu.Lock()
	p := s.proc
	s.mu.Unlock()
	if err := s.restartUnhealthy(p, health.State{}, man); err != nil {
		t.Fatalf("restartUnhealthy: %v", err)
	}
	if s.healthRestarts != 1 || s.Snapshot().Restarts != 4 {
		t.Fatalf("after a health restart: health=%d reported=%d", s.healthRestarts, s.Snapshot().Restarts)
	}
	if err := s.Deploy(sleeper(), manifest.Defaults(), nil); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if s.healthRestarts != 0 {
		t.Fatalf("a deploy should reset the budget: %d", s.healthRestarts)
	}
}

// The application sees the console's current values on every start, and a
// removed one is gone.
func TestRestartAppliesChangedEnv(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/env"
	rt := imagecfg.Runtime{Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "echo \"$MODE|$GONE|$IMG\" >> " + out + "; exec sleep 60"}, Env: []string{"IMG=image"}}
	lines := func(n int) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			b, _ := os.ReadFile(out)
			got := strings.TrimSpace(string(b))
			if strings.Count(got, "\n") == n-1 && got != "" || time.Now().After(deadline) {
				return got
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	s := newTestSupervisor(t)
	s.SetExtraEnv([]string{"MODE=a", "GONE=1"}, false)
	if err := s.Deploy(rt, manifest.Defaults(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	lines(1)
	if _, err := s.SetExtraEnv([]string{"MODE=b"}, true); err != nil {
		t.Fatalf("env change: %v", err)
	}
	lines(2)
	rt2 := rt
	rt2.Env = []string{"IMG=image2"}
	if err := s.Deploy(rt2, manifest.Defaults(), nil); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if got, want := lines(3), "a|1|image\nb||image\nb||image2"; got != want {
		t.Fatalf("the three starts saw:\n%s\nwant:\n%s", got, want)
	}
}

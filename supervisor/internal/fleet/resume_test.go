package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/fleetwidehq/fleetwide/api/v1"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/baked"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/imagecfg"
)

// resumeRig is a controller whose state directory and marker directory are
// temporary, with one release whose paths file exists.
func resumeRig(t *testing.T) (*Controller, *release) {
	t.Helper()
	old := markerDir
	markerDir = filepath.Join(t.TempDir(), ".fleetwide")
	t.Cleanup(func() { markerDir = old })
	c := New(Config{StateDir: t.TempDir()})
	rel := &release{ReleaseID: "rel_a", Digest: "sha256:a", ManifestDigest: "sha256:a",
		PathsFile: filepath.Join(c.cfg.StateDir, "paths", "rel_a.txt"),
		Process:   &imagecfg.Runtime{Entrypoint: []string{"/usr/bin/app"}}}
	if err := writePaths(rel.PathsFile, []string{"/usr/bin/app", "/etc/app.conf"}); err != nil {
		t.Fatal(err)
	}
	return c, rel
}

func TestInPlaceNeedsAMatchingMarker(t *testing.T) {
	c, rel := resumeRig(t)
	if ok, why := c.inPlace(rel); ok || why != "" {
		t.Fatalf("no marker: ok=%v why=%q, want a quiet no", ok, why)
	}
	if err := c.writeMarker(rel); err != nil {
		t.Fatal(err)
	}
	if rel.CommitID == "" {
		t.Fatal("writing the marker should set the commit id on the release")
	}
	if ok, why := c.inPlace(rel); !ok {
		t.Fatalf("matching marker: %s", why)
	}

	other := *rel
	other.CommitID = "another"
	if ok, _ := c.inPlace(&other); ok {
		t.Fatal("a record from another commit was started in place")
	}
	old := *rel
	old.CommitID = ""
	if ok, _ := c.inPlace(&old); ok {
		t.Fatal("a record with no commit id was started in place")
	}
	noProc := *rel
	noProc.Process = nil
	if ok, _ := c.inPlace(&noProc); ok {
		t.Fatal("a record with no process was started in place")
	}

	// the paths file is what cleanup trusts: changed or gone, no in-place start
	if err := writePaths(rel.PathsFile, []string{"/usr/bin/app"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.inPlace(rel); ok {
		t.Fatal("a changed paths file was accepted")
	}
	os.Remove(rel.PathsFile)
	if ok, _ := c.inPlace(rel); ok {
		t.Fatal("a missing paths file was accepted")
	}
}

// A commit removes the marker before it touches "/", so a commit that does
// not finish leaves none.
func TestRemovedMarkerMeansNotInPlace(t *testing.T) {
	c, rel := resumeRig(t)
	if err := c.writeMarker(rel); err != nil {
		t.Fatal(err)
	}
	if err := removeMarker(); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.inPlace(rel); ok {
		t.Fatal("started in place with the marker removed")
	}
	if err := removeMarker(); err != nil {
		t.Fatalf("removing a missing marker: %v", err)
	}
	os.MkdirAll(markerDir, 0o700)
	os.WriteFile(markerPath(), []byte("{half a json"), 0o600)
	if readMarker() != nil {
		t.Fatal("an unreadable marker should count as none")
	}
}

// Two quick exits make the next start write the release again, once.
func TestQuickExitsForceOneRepair(t *testing.T) {
	c, rel := resumeRig(t)
	if err := c.writeMarker(rel); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.noteExit(5*time.Second, now.Add(-2*time.Minute))
	if ok, _ := c.inPlace(rel); !ok {
		t.Fatal("one quick exit should not force a repair")
	}
	c.noteExit(5*time.Second, now.Add(-time.Minute))
	if ok, why := c.inPlace(rel); ok || why == "" {
		t.Fatal("two quick exits should force a repair")
	}
	c.repaired = true
	if ok, _ := c.inPlace(rel); !ok {
		t.Fatal("after the repair the release starts in place again")
	}
	c.noteExit(2*time.Minute, now)
	if len(c.quickExits) != 2 {
		t.Fatal("an exit after two minutes neither counts nor clears")
	}
	c.noteExit(10*time.Minute, now)
	if len(c.quickExits) != 0 || c.repaired {
		t.Fatal("an exit after a long run should clear the record")
	}
	c.quickExits = []time.Time{now.Add(-time.Hour), now.Add(-50 * time.Minute)}
	if c.recentQuickExits(now) != 0 {
		t.Fatal("exits outside the window should not count")
	}
}

func TestResumeBackoff(t *testing.T) {
	net := &FetchError{Err: errors.New("dial tcp: lookup registry: no such host")}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		if got := resumeBackoff(net, i+1); got != w {
			t.Errorf("attempt %d: %s, want %s", i+1, got, w)
		}
	}
	if got := resumeBackoff(errors.New("stage: no space left on device"), 1); got != resumeRetryLocal {
		t.Errorf("a local failure waits %s, want %s", got, resumeRetryLocal)
	}
}

// Without the current release's list of paths nothing can be told apart
// from residue, so nothing is removed.
func TestCleanupSkippedWithoutCurrentPaths(t *testing.T) {
	c, rel := resumeRig(t)
	victim := filepath.Join(t.TempDir(), "usr", "bin", "app")
	os.MkdirAll(filepath.Dir(victim), 0o755)
	os.WriteFile(victim, []byte("x"), 0o755)
	stale := filepath.Join(c.cfg.StateDir, "paths", "rel_failed.txt")
	if err := writePaths(stale, []string{victim}); err != nil {
		t.Fatal(err)
	}
	for _, breakIt := range []func(){
		func() { os.Remove(rel.PathsFile) },
		func() { os.WriteFile(rel.PathsFile, nil, 0o600) },
	} {
		breakIt()
		c.finishStaleStaging([]string{"rel_failed"}, rel)
		if _, err := os.Stat(victim); err != nil {
			t.Fatal("a file was removed although the current paths could not be read")
		}
		if _, err := os.Stat(stale); err != nil {
			t.Fatal("the stale paths file should be kept for a later cleanup")
		}
	}
}

// The saved image records of releases no longer current or previous go.
func TestPruneImages(t *testing.T) {
	c, rel := resumeRig(t)
	dir := filepath.Join(c.cfg.StateDir, "images")
	os.MkdirAll(dir, 0o700)
	for _, d := range []string{"sha256:a", "sha256:b", "sha256:c"} {
		os.WriteFile(c.imagePath(d), []byte("{}"), 0o600)
	}
	c.current = rel
	c.previous = &release{ReleaseID: "rel_b", ManifestDigest: "sha256:b"}
	c.pruneImages()
	left, _ := os.ReadDir(dir)
	if len(left) != 2 {
		t.Fatalf("kept %d records, want 2", len(left))
	}
	if _, err := os.Stat(c.imagePath("sha256:c")); err == nil {
		t.Fatal("the record of a forgotten release was kept")
	}
}

func TestCrashLoopDelay(t *testing.T) {
	for n, want := range map[int]time.Duration{3: time.Minute, 4: 2 * time.Minute, 5: 4 * time.Minute, 6: 8 * time.Minute, 7: 15 * time.Minute, 8: 15 * time.Minute} {
		if got := crashLoopDelay(n); got != want {
			t.Errorf("%d quick exits: %s, want %s", n, got, want)
		}
	}
}

// Three quick exits: the next start waits for the console instead of
// starting the application, and a console restart makes it due at once.
func TestCrashLoopWaitsAndCanBeStartedAtOnce(t *testing.T) {
	c, _ := resumeRig(t)
	c.lastExitNote = "exited with code 3"
	c.enterCrashLoop(3)
	if c.phase != "crash_loop" || !c.resumeWait || time.Until(c.resumeRetryAt) < 50*time.Second {
		t.Fatalf("phase=%q wait=%v next in %s", c.phase, c.resumeWait, time.Until(c.resumeRetryAt))
	}
	if !strings.Contains(c.lastErr, "exited with code 3") {
		t.Fatalf("the last exit should be reported: %q", c.lastErr)
	}
	if !c.resumeNow() || time.Until(c.resumeRetryAt) > 0 {
		t.Fatal("a console restart should make the start due now")
	}
	if len(c.quickExits) != 0 {
		t.Fatal("a start the console asked for begins a new count")
	}
}

func TestTakeExitIsOneShot(t *testing.T) {
	c, _ := resumeRig(t)
	c.exitRequested = true
	c.quickExits = []time.Time{time.Now(), time.Now(), time.Now()}
	if !c.takeExit() || c.takeExit() {
		t.Fatal("the exit instruction should be taken once")
	}
	if len(c.quickExits) != 0 {
		t.Fatal("an exit the console asked for is not the application's: the next start is not a crash loop")
	}
}

// A commit that did not finish is known at the next start, by release.
func TestInterruptedCommitIsRemembered(t *testing.T) {
	c, _ := resumeRig(t)
	if c.interruptedCommit() != "" {
		t.Fatal("nothing was interrupted")
	}
	c.beginCommit("rel_b")
	c.syncDirty = true
	if got := c.interruptedCommit(); got != "rel_b" {
		t.Fatalf("interrupted = %q", got)
	}
	c.endCommit()
	if c.interruptedCommit() != "" || c.syncDirty {
		t.Fatal("a finished commit should leave nothing")
	}
}

// A baked release started again keeps what the console had set for it.
func TestBakedReleaseKeepsSavedSettings(t *testing.T) {
	bk := &baked.Info{Image: "reg/app:1", Digest: "sha256:aa"}
	saved := &release{ReleaseID: "rel_1", Image: "site-registry:5000/app:1", Insecure: true, Env: []string{"A=1"}, EnvHash: "h", Manifest: "x: 1", Health: &v1.Healthcheck{}}
	rel := bakedRelease(bk, saved.ReleaseID, saved)
	if rel.Image != "site-registry:5000/app:1" || !rel.Insecure {
		t.Fatalf("the console's registry address should be kept: %q", rel.Image)
	}
	if rel.ReleaseID != "rel_1" || len(rel.Env) != 1 || rel.EnvHash != "h" || rel.Manifest == "" || rel.Health == nil || rel.PathsFile != baked.PathsFile {
		t.Fatalf("%+v", rel)
	}
	if fresh := bakedRelease(bk, "baked", nil); fresh.Env != nil || fresh.Digest != "sha256:aa" {
		t.Fatalf("%+v", fresh)
	}
}

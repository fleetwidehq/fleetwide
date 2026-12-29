package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	v1 "github.com/fleetwidehq/fleetwide/api/v1"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/layercache"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/registry"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/unpack"
)

func TestRetryable(t *testing.T) {
	fetch := func(err error) error { return &FetchError{Err: fmt.Errorf("fetch r/app@sha256:x: %w", err)} }
	for _, tc := range []struct {
		name        string
		err         error
		gap         bool
		again, slow bool
	}{
		{"dns down", fetch(&net.DNSError{Err: "no such host", Name: "registry", IsNotFound: true}), false, true, false},
		{"deadline", fetch(context.DeadlineExceeded), false, true, false},
		{"layer damaged in transit", fetch(layercache.ErrDigestMismatch), false, true, false},
		{"server error", fetch(&transport.Error{StatusCode: 503}), false, true, false},
		{"unknown", errors.New("something new"), false, true, false},
		{"refused", fetch(&transport.Error{StatusCode: 401}), false, true, true},
		{"forbidden", fetch(&transport.Error{StatusCode: 403}), false, true, true},
		{"not found", fetch(&transport.Error{StatusCode: 404}), false, true, true},
		{"disk full while staging", fmt.Errorf("stage: write /x: %w", syscall.ENOSPC), false, true, true},
		{"no room for the image", fmt.Errorf("%w: root filesystem has 1 MB free", errNoSpace), false, true, true},
		{"wrong image", fmt.Errorf("%w: console said a, registry served b", errDigest), false, false, false},
		{"no build for the platform", fetch(fmt.Errorf("%w: r/app has no linux/arm64 image", registry.ErrNoPlatform)), false, false, false},
		{"not an image", fetch(registry.ErrNotImage), false, false, false},
		{"cannot be written here", &unpack.PreflightError{Path: "/usr", Reason: "read-only"}, false, false, false},
		{"anything after the old app stopped", fetch(context.DeadlineExceeded), true, false, false},
		{"no error", nil, false, false, false},
	} {
		again, slow := retryable(tc.err, tc.gap)
		if again != tc.again || slow != tc.slow {
			t.Errorf("%s: again=%v slow=%v, want %v %v", tc.name, again, slow, tc.again, tc.slow)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		if got := retryDelay(i+1, false); got != w {
			t.Errorf("attempt %d: %s, want %s", i+1, got, w)
		}
	}
	if got := retryDelay(1, true); got != retryMax {
		t.Errorf("a slow failure waits %s, want %s", got, retryMax)
	}
	for i := 0; i < 200; i++ {
		if j := jitter(10 * time.Minute); j < 8*time.Minute || j > 12*time.Minute {
			t.Fatalf("jitter %s is outside a fifth either way", j)
		}
	}
}

// A failure that can mend sets no mark; attempts count up for one release
// and start again for the next.
func TestRetryLaterSetsNoMark(t *testing.T) {
	c := New(Config{StateDir: t.TempDir()})
	c.retryLater("rel_a", errors.New("dns down"), false)
	c.retryLater("rel_a", errors.New("dns down"), false)
	if c.failed != "" {
		t.Fatalf("failed mark %q set by a retry", c.failed)
	}
	if c.retry == nil || c.retry.Attempts != 2 || c.retry.ReleaseID != "rel_a" || !c.retry.NextAt.After(time.Now()) {
		t.Fatalf("retry state: %+v", c.retry)
	}
	c.retryLater("rel_b", errors.New("dns down"), false)
	if c.retry.Attempts != 1 || c.retry.ReleaseID != "rel_b" {
		t.Fatalf("another release should start a new count: %+v", c.retry)
	}
	// kept across a restart
	c2 := New(Config{StateDir: c.cfg.StateDir})
	var m meta
	readJSON(t, c2.cfg.StateDir+"/meta.json", &m)
	if m.Retry == nil || m.Retry.ReleaseID != "rel_b" || m.Retry.Attempts != 1 {
		t.Fatalf("retry state not saved: %+v", m.Retry)
	}
}

// The console's clear names the count it saw. It clears that mark, and not
// one set since.
func TestClearFailedHonorsTheCount(t *testing.T) {
	c := New(Config{StateDir: t.TempDir()})
	c.mu.Lock()
	c.failLocked("rel_a", v1.FailDeploy)
	c.mu.Unlock()
	if c.failSeq != 1 || c.residue != "rel_a" {
		t.Fatalf("seq=%d residue=%q", c.failSeq, c.residue)
	}

	c.clearFailed([]v1.ClearFailed{{ID: "rel_other", Seq: 1}})
	if c.failed != "rel_a" {
		t.Fatal("a clear for another release cleared this one")
	}
	c.clearFailed([]v1.ClearFailed{{ID: "rel_a", Seq: 1}})
	if c.failed != "" || c.failedCause != "" {
		t.Fatalf("mark not cleared: %q", c.failed)
	}
	if c.residue != "rel_a" {
		t.Fatal("clearing the mark must not lose the cleanup of its files")
	}

	// it fails again before the console has seen the clear land
	c.mu.Lock()
	c.failLocked("rel_a", v1.FailHealth)
	c.mu.Unlock()
	c.clearFailed([]v1.ClearFailed{{ID: "rel_a", Seq: 1}}) // the same clear, repeated
	if c.failed != "rel_a" || c.failedCause != v1.FailHealth || c.failSeq != 2 {
		t.Fatalf("a repeated clear removed a later failure: failed=%q seq=%d", c.failed, c.failSeq)
	}
	c.clearFailed([]v1.ClearFailed{{ID: "rel_a", Seq: 2}})
	if c.failed != "" {
		t.Fatal("a clear that names the new count should clear it")
	}

	// snapshots follow the same rule
	c.snapFailed, c.snapAttempts = "snap_1", map[string]int{"snap_1": 3}
	c.failSeq++
	c.clearFailed([]v1.ClearFailed{{ID: "snap_1", Seq: 2}})
	if c.snapFailed != "snap_1" {
		t.Fatal("a stale clear removed a snapshot mark")
	}
	c.clearFailed([]v1.ClearFailed{{ID: "snap_1", Seq: 3}})
	if c.snapFailed != "" || c.snapAttempts["snap_1"] != 0 {
		t.Fatal("snapshot mark not cleared")
	}
}

func TestMayUpdate(t *testing.T) {
	c := New(Config{StateDir: t.TempDir()})
	if err := c.mayUpdate(); err != nil {
		t.Fatal(err)
	}
	c.holding = true
	if err := c.mayUpdate(); !errors.Is(err, errWithheld) {
		t.Fatalf("closed window: %v", err)
	}
	c.holding, c.suspended = false, true
	if err := c.mayUpdate(); !errors.Is(err, errWithheld) {
		t.Fatalf("suspended: %v", err)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// The console names another release while one is being fetched: the one in
// flight is ended. Once it has reached the switch it is left to finish.
func TestNewTargetEndsAFetchInFlight(t *testing.T) {
	c, _ := resumeRig(t)
	ended := 0
	arm := func() {
		c.snapBusy, c.snapFor, c.snapRel, c.snapSwitching, c.snapSuperseded = true, "snap5", "rel_5", false, false
		c.snapCancel = func() { ended++ }
	}
	arm()
	c.applySnapshot(context.Background(), &v1.Desired{ReleaseID: "rel_5", Image: "r/app:5", Snapshot: "snap5"})
	if ended != 0 || c.snapSuperseded {
		t.Fatal("the same target should leave the fetch alone")
	}
	c.applySnapshot(context.Background(), &v1.Desired{ReleaseID: "rel_6", Image: "r/app:6", Snapshot: "snap6"})
	if ended != 1 || !c.snapSuperseded {
		t.Fatalf("a new target should end the fetch: ended=%d", ended)
	}
	if !c.endSuperseded("rel_5") || c.snapBusy || c.failed != "" || c.retry != nil {
		t.Fatalf("ending it should leave no mark and no retry: busy=%v failed=%q", c.snapBusy, c.failed)
	}
	if c.endSuperseded("rel_5") {
		t.Fatal("it ends once")
	}
	arm()
	c.snapSwitching = true
	before := ended
	c.applySnapshot(context.Background(), &v1.Desired{ReleaseID: "rel_6", Image: "r/app:6", Snapshot: "snap6"})
	if ended != before || c.snapSuperseded {
		t.Fatal("an update that reached its switch runs to its end")
	}
}

// Variables sent while a release was being fetched are the ones it starts
// with; variables for another release are not.
func TestReleaseStartsWithTheLatestVariables(t *testing.T) {
	c, _ := resumeRig(t)
	c.snapBusy = true
	c.snapRel = "rel_5"
	c.applySnapshot(context.Background(), &v1.Desired{ReleaseID: "rel_5", Image: "r/app:5", Env: []v1.EnvVar{{Name: "SITE", Value: "new"}}, EnvHash: "h2"})
	rel := &release{ReleaseID: "rel_5", Env: []string{"SITE=old"}, EnvHash: "h1"}
	c.latestEnvFor(rel)
	if len(rel.Env) != 1 || rel.Env[0] != "SITE=new" || rel.EnvHash != "h2" {
		t.Fatalf("%v %s", rel.Env, rel.EnvHash)
	}
	other := &release{ReleaseID: "rel_4", Env: []string{"SITE=old"}, EnvHash: "h1"}
	c.latestEnvFor(other)
	if other.Env[0] != "SITE=old" {
		t.Fatal("variables for another release were applied")
	}
}

// A read-only root filesystem does not heal by waiting.
func TestReadOnlyRootIsNotRetried(t *testing.T) {
	err := &FetchError{Err: fmt.Errorf("the root filesystem is read-only (%w)", syscall.EROFS)}
	if again, _ := retryable(err, false); again {
		t.Fatal("a read-only root should fail at once, not be retried")
	}
}

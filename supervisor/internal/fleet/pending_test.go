package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pendingController(t *testing.T) *Controller {
	t.Helper()
	c := New(Config{StateDir: t.TempDir()})
	return c
}

// A release whose application exited before it was confirmed is left for the
// previous one, and the choice is on disk before anything starts.
func TestEscapeUnconfirmedRollsBack(t *testing.T) {
	c := pendingController(t)
	cur := &release{ReleaseID: "rel_new", Digest: "sha256:new"}
	prev := &release{ReleaseID: "rel_old", Digest: "sha256:old"}
	c.pending, c.pendingExited = "rel_new", true

	got := c.escapeUnconfirmed(cur, prev)
	if got != prev {
		t.Fatalf("resumes %s, want rel_old", got.ReleaseID)
	}
	if c.failed != "rel_new" || c.pending != "" || c.pendingExited || c.previous != nil {
		t.Fatalf("state after: failed=%q pending=%q exited=%v previous=%v", c.failed, c.pending, c.pendingExited, c.previous)
	}
	if onDisk := c.loadRelease("current.json"); onDisk == nil || onDisk.ReleaseID != "rel_old" {
		t.Fatalf("current.json: %+v", onDisk)
	}
	if c.loadRelease("previous.json") != nil {
		t.Fatal("previous.json should be gone")
	}
	var m meta
	b, _ := os.ReadFile(filepath.Join(c.cfg.StateDir, "meta.json"))
	if json.Unmarshal(b, &m) != nil || m.FailedReleaseID != "rel_new" || m.PendingReleaseID != "" {
		t.Fatalf("meta.json: %s", b)
	}
	if len(c.events) != 1 || c.events[0].Type != "rollback" || c.events[0].Release != "rel_new" {
		t.Fatalf("events: %+v", c.events)
	}
}

func TestEscapeUnconfirmedKeepsCurrent(t *testing.T) {
	cur := &release{ReleaseID: "rel_new", Digest: "sha256:new"}
	prev := &release{ReleaseID: "rel_old", Digest: "sha256:old"}
	cases := []struct {
		name        string
		pending     string
		exited      bool
		prev        *release
		wantPending string
	}{
		{"stopped by a signal or a power cut, still unconfirmed", "rel_new", false, prev, "rel_new"},
		{"exited but nothing to go back to", "rel_new", true, nil, "rel_new"},
		{"confirmed release that exited", "", false, prev, ""},
		{"a record for another release", "rel_other", true, prev, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := pendingController(t)
			c.pending, c.pendingExited = tc.pending, tc.exited
			if got := c.escapeUnconfirmed(cur, tc.prev); got != cur {
				t.Fatalf("resumes %s, want rel_new", got.ReleaseID)
			}
			if c.failed != "" || c.pending != tc.wantPending || c.pendingExited || c.current != cur || c.previous != tc.prev {
				t.Fatalf("state after: failed=%q pending=%q exited=%v", c.failed, c.pending, c.pendingExited)
			}
			if len(c.events) != 0 {
				t.Fatalf("events: %+v", c.events)
			}
		})
	}
}

// A state file that cannot be written keeps its previous content.
func TestPersistKeepsOldOnFailure(t *testing.T) {
	c := pendingController(t)
	var logged []string
	c.log = func(f string, a ...any) { logged = append(logged, f) }
	c.persistReleases(&release{ReleaseID: "rel_a", Digest: "sha256:a"}, nil, "")
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	os.Chmod(c.cfg.StateDir, 0o500)
	defer os.Chmod(c.cfg.StateDir, 0o700)
	c.persistReleases(&release{ReleaseID: "rel_b", Digest: "sha256:b"}, nil, "")
	if r := c.loadRelease("current.json"); r == nil || r.ReleaseID != "rel_a" {
		t.Fatalf("current.json after a failed write: %+v", r)
	}
	if len(logged) == 0 || !strings.Contains(strings.Join(logged, " "), "previous copy is kept") {
		t.Fatalf("the failure was not logged: %v", logged)
	}
}

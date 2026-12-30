package fleet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/baked"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/manifest"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/registry"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/rootfs"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/statefile"
)

// markerDir holds the marker inside the container's own root filesystem. It
// is a variable so a test can move it.
var markerDir = "/.fleetwide"

func markerPath() string { return filepath.Join(markerDir, "release") }

// marker says that a release's files are completely in "/". It is removed
// before a commit touches "/" and written after the commit has finished, so
// it never describes a root that is partly written. CommitID ties it to the
// record in the state directory, which may live on another volume.
type marker struct {
	ReleaseID      string `json:"release_id"`
	ManifestDigest string `json:"manifest_digest,omitempty"`
	CommitID       string `json:"commit_id"`
	PathsSHA256    string `json:"paths_sha256"`
}

func readMarker() *marker {
	b, err := os.ReadFile(markerPath())
	if err != nil {
		return nil
	}
	var m marker
	if json.Unmarshal(b, &m) != nil || m.CommitID == "" {
		return nil
	}
	return &m
}

func removeMarker() error { return statefile.Remove(markerPath()) }

// writeMarker flushes what the commit wrote, then records rel as complete
// under a new commit id, which it also sets on rel.
func (c *Controller) writeMarker(rel *release) error {
	sum, err := fileSHA256(rel.PathsFile)
	if err != nil {
		return fmt.Errorf("paths file: %w", err)
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	if err := os.MkdirAll(markerDir, 0o700); err != nil {
		return err
	}
	syncFilesystems()
	m := marker{ReleaseID: rel.ReleaseID, ManifestDigest: rel.ManifestDigest, CommitID: hex.EncodeToString(id[:]), PathsSHA256: sum}
	b, _ := json.Marshal(m)
	if err := statefile.Write(markerPath(), b, 0o600); err != nil {
		return err
	}
	rel.CommitID = m.CommitID
	return nil
}

func fileSHA256(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(b) == 0 {
		return "", errors.New("empty")
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

// FetchError is a failure to get an image from its registry, as opposed to
// one writing it.
type FetchError struct{ Err error }

func (e *FetchError) Error() string { return "fetch: " + e.Err.Error() }
func (e *FetchError) Unwrap() error { return e.Err }

func (c *Controller) imagePath(digest string) string {
	return filepath.Join(c.cfg.StateDir, "images", strings.TrimPrefix(digest, "sha256:")+".json")
}

// saveImage keeps the manifest and config of a fetched image in the state
// directory, so the image can be written again from the layer cache.
func (c *Controller) saveImage(img *registry.Image) {
	s := img.Saved()
	if s == nil {
		return
	}
	p := c.imagePath(s.Digest)
	if _, err := os.Stat(p); err == nil {
		return
	}
	b, err := json.Marshal(s)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
			err = statefile.Write(p, b, 0o600)
		}
	}
	if err != nil {
		c.log("state: image record %s not saved: %v", shortDigest(s.Digest), err)
	}
}

// pruneImages removes the saved image records of every release but the
// current and the previous one.
func (c *Controller) pruneImages() {
	keep := map[string]bool{}
	c.mu.Lock()
	for _, r := range []*release{c.current, c.previous} {
		if r != nil && r.ManifestDigest != "" {
			keep[filepath.Base(c.imagePath(r.ManifestDigest))] = true
		}
	}
	c.mu.Unlock()
	dir := filepath.Join(c.cfg.StateDir, "images")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && !keep[e.Name()] {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// fromCache returns rel's image rebuilt from its saved record and the layer
// cache, or nil when that is not possible and the registry has to be asked.
func (c *Controller) fromCache(rel *release) *rootfs.Fetched {
	if rel.ManifestDigest == "" {
		return nil
	}
	b, err := os.ReadFile(c.imagePath(rel.ManifestDigest))
	if err != nil {
		return nil
	}
	var s registry.Saved
	if err := json.Unmarshal(b, &s); err != nil {
		c.log("image record %s is unreadable: %v", shortDigest(rel.ManifestDigest), err)
		return nil
	}
	f, err := rootfs.FromCache(&s, c.fetchOptions(rel.Insecure, rel.SkipVerify, rel.Auth, rel.Digest))
	if err != nil {
		c.log("release %s cannot be written from the cache: %v", rel.ReleaseID, err)
		return nil
	}
	if !f.Image.Matches(rel.Digest) {
		c.log("image record %s is not release %s", shortDigest(rel.ManifestDigest), rel.ReleaseID)
		return nil
	}
	return f
}

// quickExit is how soon after its start an application's exit counts as a
// failed start, and quickExitWindow how far back such exits are counted.
// An application that stays up for steadyUptime clears the count.
// crashLoopExits recent quick exits put the next start in crash-loop mode,
// which waits crashLoopMin, doubling to crashLoopMax, before each start.
const (
	quickExit       = 60 * time.Second
	quickExitWindow = 15 * time.Minute
	steadyUptime    = 5 * time.Minute
	crashLoopExits  = 3
	crashLoopMin    = time.Minute
	crashLoopMax    = 15 * time.Minute
)

// exitRequestedCode is the process's exit code after the console's Exit.
const exitRequestedCode = 1

// crashLoopDelay is the wait before a start after n recent quick exits.
func crashLoopDelay(n int) time.Duration {
	d := crashLoopMin
	for i := crashLoopExits; i < n && d < crashLoopMax; i++ {
		d *= 2
	}
	if d > crashLoopMax {
		d = crashLoopMax
	}
	return d
}

// enterCrashLoop puts this start in crash-loop mode: the console is
// talked to first, and the application is started when the wait is over or
// sooner, when the console sends a release, a variable change or a restart.
func (c *Controller) enterCrashLoop(n int) {
	wait := crashLoopDelay(n)
	c.mu.Lock()
	c.resumeWait = true
	c.resumeRetryAt = time.Now().Add(wait)
	c.phase = "crash_loop"
	c.lastErr = fmt.Sprintf("the application exited within a minute of each of its last %d starts", n)
	if c.lastExitNote != "" {
		c.lastErr += " (last: " + c.lastExitNote + ")"
	}
	msg := c.lastErr
	c.mu.Unlock()
	c.log("crash loop: %s; the console is asked first, the next start is in %s", msg, wait)
	c.event("crash_loop", msg+"; next start in "+wait.String(), c.currentID())
}

// settleExits forgets the quick exits once the application has stayed up.
func (c *Controller) settleExits() {
	if !c.sup.AppRunning() || c.sup.Uptime() < steadyUptime {
		return
	}
	c.mu.Lock()
	had := len(c.quickExits) > 0
	c.quickExits, c.repaired = nil, false
	c.mu.Unlock()
	if had {
		c.saveState()
	}
}

// takeExit reports the console's Exit instruction, once. The exit that
// follows is not the application's own: earlier quick exits are forgotten.
func (c *Controller) takeExit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.exitRequested
	c.exitRequested = false
	if was {
		c.quickExits, c.repaired = nil, false
	}
	return was
}

// recentQuickExits is how many of the recorded quick exits are inside the
// window.
func (c *Controller) recentQuickExits(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.quickExits {
		if now.Sub(t) < quickExitWindow {
			n++
		}
	}
	return n
}

// noteExit records an application exit that was its own: a quick one is
// added to the list, one after a steady run clears it.
func (c *Controller) noteExit(up time.Duration, now time.Time) {
	c.mu.Lock()
	switch {
	case up < quickExit:
		c.quickExits = append(c.quickExits, now)
		if len(c.quickExits) > 8 {
			c.quickExits = c.quickExits[len(c.quickExits)-8:]
		}
	case up >= steadyUptime:
		c.quickExits, c.repaired = nil, false
	}
	c.mu.Unlock()
}

// inPlace reports whether cur's files are completely in "/", and when not,
// why.
func (c *Controller) inPlace(cur *release) (bool, string) {
	m := readMarker()
	switch {
	case m == nil:
		return false, "" // a new container, or a commit that did not finish
	case cur.CommitID == "" || m.CommitID != cur.CommitID:
		return false, "the files in / are from another commit"
	case cur.Process == nil || len(cur.Process.Argv(nil)) == 0:
		return false, "the release's process is not on record"
	}
	sum, err := fileSHA256(cur.PathsFile)
	if err != nil || sum != m.PathsSHA256 {
		return false, "the release's paths file is missing or changed"
	}
	c.mu.Lock()
	repaired := c.repaired
	c.mu.Unlock()
	if c.recentQuickExits(time.Now()) >= 2 && !repaired {
		return false, "the application exited right after its last starts; writing the release again"
	}
	return true, ""
}

// startCommitted starts cur from the files already in "/": nothing is
// fetched, staged or written but the variable files.
func (c *Controller) startCommitted(cur *release) error {
	var man *manifest.Manifest
	var err error
	if cur.Manifest != "" {
		man, err = manifest.Parse([]byte(cur.Manifest), "console")
	} else {
		man, err = manifest.Load("/", "")
	}
	if err != nil {
		return err
	}
	if man.Ready.Listen != "" {
		c.sup.EnableReady(man.Ready.Listen)
	}
	c.mu.Lock()
	h := c.health
	c.mu.Unlock()
	if h == nil {
		h = cur.Health
	}
	if h != nil {
		man.Health = mergeHealth(man.Health, h)
		c.sup.EnableReady(h.ReadyListen)
	}
	info := map[string]any{
		"release":    map[string]any{"id": cur.ReleaseID, "reference": cur.Image, "digest": cur.Digest, "platform": cur.Platform},
		"supervisor": c.cfg.SupervisorVer,
	}
	if c.ident != nil {
		info["installation"] = c.ident.InstallationID
	}
	c.sup.SetInfo(info)
	c.sup.SetExtraEnv(cur.Env, false)
	return c.sup.Deploy(*cur.Process, man, nil)
}

// resume brings the current release back at start: in place when its files
// are in "/", otherwise written again, from the cache when it is all there
// and from the registry when not. leftover is cleaned up either way.
func (c *Controller) resume(ctx context.Context, cur *release, leftover []string) error {
	ok, why := c.inPlace(cur)
	if ok {
		c.finishStaleStaging(leftover, cur)
		err := c.startCommitted(cur)
		if err == nil {
			c.log("started release %s from the files in /: nothing fetched, nothing written", cur.ReleaseID)
			c.event("started", "supervisor started; application started from the files on disk, nothing fetched"+c.afterAttempts(), cur.ReleaseID)
			return nil
		}
		c.log("release %s could not be started in place: %v; writing it again", cur.ReleaseID, err)
		why = "it could not be started in place: " + err.Error()
	} else if why != "" {
		c.log("release %s is not started in place: %s", cur.ReleaseID, why)
	}
	repair := c.recentQuickExits(time.Now()) >= 2
	if _, err := c.deploy(ctx, cur, false, nil); err != nil {
		return err
	}
	if why == "" {
		why = "its files were not in place"
	}
	c.event("started", clip("supervisor started; release written again before the application started: "+why, 300)+c.afterAttempts(), cur.ReleaseID)
	if repair {
		c.mu.Lock()
		c.repaired = true
		c.mu.Unlock()
	}
	c.finishStaleStaging(leftover, cur)
	return nil
}

// Resume retry: how long to wait after a failed attempt. A registry that
// could not be reached is asked again soon; a failure writing the release
// costs a full copy each time and waits longer.
const (
	resumeRetryMin   = 10 * time.Second
	resumeRetryMax   = 5 * time.Minute
	resumeRetryLocal = 30 * time.Minute
)

func resumeBackoff(err error, attempts int) time.Duration {
	var fe *FetchError
	if !errors.As(err, &fe) {
		return resumeRetryLocal
	}
	d := resumeRetryMin
	for i := 1; i < attempts && d < resumeRetryMax; i++ {
		d *= 2
	}
	if d > resumeRetryMax {
		d = resumeRetryMax
	}
	return d
}

// tryResume makes one attempt to start the current release and records the
// outcome: running, or waiting with the time of the next attempt.
func (c *Controller) tryResume(ctx context.Context) {
	c.mu.Lock()
	cur, leftover := c.current, c.resumeLeftover
	c.mu.Unlock()
	if cur == nil {
		return
	}
	err := c.resume(ctx, cur, leftover)
	if err != nil && ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	if err == nil {
		c.resumeWait, c.resumeAttempts, c.resumeLeftover = false, 0, nil
		c.lastErr = ""
		c.phase = "running"
		c.mu.Unlock()
		c.saveState()
		return
	}
	c.resumeWait = true
	c.resumeAttempts++
	wait := resumeBackoff(err, c.resumeAttempts)
	c.resumeRetryAt = time.Now().Add(wait)
	c.lastErr = err.Error()
	c.phase = "waiting"
	c.mu.Unlock()
	c.log("release %s not started: %v; trying again in %s", cur.ReleaseID, err, wait)
}

// retryResume makes the next attempt when one is due. It stands aside while
// the container is suspended or an update is in flight, and stops once an
// application runs.
func (c *Controller) retryResume(ctx context.Context) {
	c.mu.Lock()
	due := c.resumeWait && !c.suspended && !c.snapBusy && !time.Now().Before(c.resumeRetryAt)
	c.mu.Unlock()
	if !due {
		return
	}
	if c.sup.AppRunning() {
		c.mu.Lock()
		c.resumeWait, c.resumeAttempts, c.resumeLeftover = false, 0, nil
		c.mu.Unlock()
		return
	}
	c.tryResume(ctx)
}

// resumeNow makes the next attempt due at once. It reports whether a resume
// was waiting.
func (c *Controller) resumeNow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.resumeWait {
		return false
	}
	c.resumeRetryAt = time.Time{}
	if c.phase == "crash_loop" {
		// the console changed something: the count starts again
		c.quickExits, c.repaired = nil, false
	}
	return true
}

// The commit flag exists while a release's files are being written over
// "/", and holds that release's id. Left behind by a run that ended there,
// it says "/" is part one release and part another.
func (c *Controller) commitFlag() string { return filepath.Join(c.cfg.StateDir, "committing") }

func (c *Controller) beginCommit(id string) {
	_ = statefile.Write(c.commitFlag(), []byte(id), 0o600)
}

func (c *Controller) endCommit() {
	_ = statefile.Remove(c.commitFlag())
	c.mu.Lock()
	c.syncDirty = false
	c.mu.Unlock()
}

// interruptedCommit is the release whose commit an earlier run did not
// finish, or "".
func (c *Controller) interruptedCommit() string {
	b, err := os.ReadFile(c.commitFlag())
	if err != nil {
		return ""
	}
	if id := strings.TrimSpace(string(b)); id != "" {
		return id
	}
	return "unknown"
}

// bakedRelease is the record for a baked image's release: saved's id,
// variables, manifest, health, credential and registry address when there
// is one.
func bakedRelease(bk *baked.Info, id string, saved *release) *release {
	rel := &release{ReleaseID: id, Image: bk.Image, Digest: bk.Digest, IndexDigest: bk.IndexDigest, Platform: bk.Platform, PathsFile: baked.PathsFile}
	if saved != nil {
		rel.Env, rel.EnvHash, rel.Manifest, rel.Health, rel.Auth = saved.Env, saved.EnvHash, saved.Manifest, saved.Health, saved.Auth
		if saved.Image != "" {
			// where the console says the image is, as this device reaches it
			rel.Image, rel.Insecure, rel.SkipVerify = saved.Image, saved.Insecure, saved.SkipVerify
		}
	}
	return rel
}

package fleet

import (
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	v1 "github.com/fleetwidehq/fleetwide/api/v1"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/registry"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/unpack"
)

var (
	// errDigest: the registry served an image other than the pinned one.
	errDigest = errors.New("digest mismatch")
	// errNoSpace: the root filesystem cannot hold the image.
	errNoSpace = errors.New("not enough space")
	// errWithheld: the update was called off before anything was stopped.
	errWithheld = errors.New("withheld")
)

// retryState is an update that is being tried again.
type retryState struct {
	ReleaseID string    `json:"release_id"`
	Reason    string    `json:"reason"`
	Attempts  int       `json:"attempts"`
	NextAt    time.Time `json:"next_at"`
}

// Retry intervals: the first wait, the longest, and the wait for a failure
// that time alone seldom mends (refused, not found, no space).
const (
	retryMin = time.Minute
	retryMax = 30 * time.Minute
)

// retryable sorts a failed update. One that stopped the old application
// (gap) is never tried again by itself. Before that, an image that is the
// wrong one, has no build for this platform, is not runnable, or cannot be
// written by this container is final; anything else is tried again, and
// slow reports the failures that wait the longest interval.
func retryable(err error, gap bool) (again, slow bool) {
	if err == nil || gap {
		return false, false
	}
	var pf *unpack.PreflightError
	switch {
	case errors.Is(err, errDigest), errors.Is(err, registry.ErrNoPlatform), errors.Is(err, registry.ErrNotImage), errors.Is(err, syscall.EROFS), errors.As(err, &pf):
		return false, false
	case errors.Is(err, errNoSpace), errors.Is(err, syscall.ENOSPC):
		return true, true
	}
	var te *transport.Error
	if errors.As(err, &te) {
		switch te.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return true, true
		}
	}
	return true, false
}

// retryDelay is the wait before attempt number attempts+1.
func retryDelay(attempts int, slow bool) time.Duration {
	if slow {
		return retryMax
	}
	d := retryMin
	for i := 1; i < attempts && d < retryMax; i++ {
		d *= 2
	}
	if d > retryMax {
		d = retryMax
	}
	return d
}

// jitter spreads d by a fifth either way, so a site's containers do not
// all ask at the same moment.
func jitter(d time.Duration) time.Duration {
	return d - d/5 + time.Duration(rand.Int63n(int64(2*d/5)+1))
}

// retryLater records that the update to relID failed with err and when it
// is tried next. No failed mark is set: the console keeps offering the
// release, and the offer after NextAt starts the next attempt.
func (c *Controller) retryLater(relID string, err error, slow bool) {
	c.mu.Lock()
	r := c.retry
	if r == nil || r.ReleaseID != relID {
		r = &retryState{ReleaseID: relID}
	} else {
		cp := *r
		r = &cp
	}
	changed := r.Reason != err.Error()
	r.Attempts++
	r.Reason = err.Error()
	wait := jitter(retryDelay(r.Attempts, slow))
	r.NextAt = time.Now().Add(wait)
	c.retry = r
	c.lastErr = r.Reason
	attempts := r.Attempts
	c.mu.Unlock()
	c.saveState()
	c.log("update to %s not done (attempt %d): %v; trying again in %s", relID, attempts, err, wait.Round(time.Second))
	if changed {
		c.event("update_retry", fmt.Sprintf("%v; trying again", err), relID)
	}
}

// failLocked sets the failed mark; the caller holds c.mu.
func (c *Controller) failLocked(id, cause string) {
	if c.failed != id {
		c.failSeq++
	}
	c.failed, c.failedCause = id, cause
	c.residue = id
	if c.retry != nil && c.retry.ReleaseID == id {
		c.retry = nil
	}
}

// clearFailed forgets the marks the console names, when they are the ones
// it saw: a mark set after the console's count is kept.
func (c *Controller) clearFailed(list []v1.ClearFailed) {
	if len(list) == 0 {
		return
	}
	var cleared []string
	c.mu.Lock()
	for _, cf := range list {
		if cf.ID == "" || cf.Seq < c.failSeq {
			continue
		}
		if cf.ID == c.failed {
			c.failed, c.failedCause, c.lastErr = "", "", ""
			cleared = append(cleared, cf.ID)
		}
		if cf.ID == c.snapFailed {
			c.snapFailed = ""
			delete(c.snapAttempts, cf.ID)
			c.snapRetryAt = time.Time{}
			cleared = append(cleared, cf.ID)
		}
	}
	c.mu.Unlock()
	if len(cleared) == 0 {
		return
	}
	c.saveState()
	for _, id := range cleared {
		c.log("the console allows %s to be tried again", id)
	}
}

// mayUpdate is asked just before an update stops the old application.
func (c *Controller) mayUpdate() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.suspended:
		return fmt.Errorf("%w: the container is suspended", errWithheld)
	case c.holding:
		return fmt.Errorf("%w: the fleet's update window is closed", errWithheld)
	}
	return nil
}

// restingPhase sets the phase after an update that changed nothing.
func (c *Controller) restingPhase() {
	running := c.sup.AppRunning()
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.suspended:
	case running:
		c.phase = "running"
	default:
		c.phase = "waiting"
	}
}

// envNote is a set of console variables and the release they are for.
type envNote struct {
	Release string
	Env     []string
	Hash    string
}

// sameTarget reports whether d asks for what the update in flight is for:
// the same snapshot when both name one, otherwise the same release.
func sameTarget(d *v1.Desired, snapshot, release string) bool {
	if d.Snapshot != "" && snapshot != "" {
		return d.Snapshot == snapshot
	}
	return d.ReleaseID == release
}

// snapDoneLocked ends the record of the update in flight.
func (c *Controller) snapDoneLocked() {
	c.snapBusy, c.snapSwitching = false, false
	if c.snapCancel != nil {
		c.snapCancel()
		c.snapCancel = nil
	}
}

// endSuperseded ends an update the console replaced while it was being
// fetched, and reports whether it did. Nothing is marked and nothing is
// retried: what was downloaded stays in the cache.
func (c *Controller) endSuperseded(id string) bool {
	c.mu.Lock()
	if !c.snapSuperseded {
		c.mu.Unlock()
		return false
	}
	c.snapSuperseded = false
	c.snapDoneLocked()
	c.mu.Unlock()
	c.restingPhase()
	c.event("update_superseded", "dropped before its switch: the fleet moved to another release", id)
	return true
}

// latestEnvFor gives rel the console's most recent variables when they are
// for this release and newer than the ones it was offered with.
func (c *Controller) latestEnvFor(rel *release) {
	c.mu.Lock()
	n := c.envLatest
	c.mu.Unlock()
	if n.Release == "" || n.Release != rel.ReleaseID || n.Hash == rel.EnvHash {
		return
	}
	rel.Env, rel.EnvHash = n.Env, n.Hash
	c.log("release %s starts with the variables the console sent while it was being fetched", rel.ReleaseID)
}

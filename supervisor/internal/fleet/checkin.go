package fleet

import (
	"fmt"
	"strings"
	"time"
)

// reconnectAfter is how many check-ins in a row must fail before reaching
// the console again is reported as an event.
const reconnectAfter = 3

// noteCheckIn counts check-ins that fail in a row and, at the first one
// that succeeds after reconnectAfter or more, records how long the console
// could not be reached and the last error.
func (c *Controller) noteCheckIn(err error, now time.Time) {
	c.mu.Lock()
	if err != nil {
		if c.hbFails == 0 {
			c.hbFailSince = now
		}
		c.hbFails++
		c.hbFailErr = err.Error()
		c.mu.Unlock()
		return
	}
	fails, since, last := c.hbFails, c.hbFailSince, c.hbFailErr
	c.hbFails, c.hbFailSince, c.hbFailErr = 0, time.Time{}, ""
	rel := ""
	if c.current != nil {
		rel = c.current.ReleaseID
	}
	c.mu.Unlock()
	if fails < reconnectAfter {
		return
	}
	c.event("reconnected", fmt.Sprintf("after %s; %d check-in(s) failed, last: %s", roundDur(now.Sub(since)), fails, errTail(last)), rel)
}

// afterAttempts words the failed starts before this one, "" when there
// were none.
func (c *Controller) afterAttempts() string {
	c.mu.Lock()
	n := c.resumeAttempts
	c.mu.Unlock()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("; %d earlier attempt(s) failed", n)
}

// errTail is the end of a wrapped error, where the cause is: its last two
// parts, at most 120 characters.
func errTail(msg string) string {
	parts := strings.Split(msg, ": ")
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return clip(strings.Join(parts, ": "), 120)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// roundDur is d to the second below a minute, to the minute above an hour.
func roundDur(d time.Duration) time.Duration {
	switch {
	case d >= time.Hour:
		return d.Round(time.Minute)
	case d >= time.Minute:
		return d.Round(time.Second)
	}
	return d.Round(100 * time.Millisecond)
}

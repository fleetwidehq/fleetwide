package fleet

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNoteCheckIn(t *testing.T) {
	c := &Controller{current: &release{ReleaseID: "rel_1"}}
	c.log = func(string, ...any) {}
	t0 := time.Date(2026, 12, 30, 2, 52, 46, 0, time.UTC)
	// two failures, then success: too short to report
	c.noteCheckIn(errors.New("x"), t0)
	c.noteCheckIn(errors.New("x"), t0.Add(10*time.Second))
	c.noteCheckIn(nil, t0.Add(20*time.Second))
	if len(c.events) != 0 {
		t.Fatalf("two failed check-ins are not an event: %v", c.events)
	}
	// ten failures over two and a half minutes, then success
	for i := 0; i < 10; i++ {
		c.noteCheckIn(errors.New(`heartbeat: Post "https://console/v1/supervisor/heartbeat": read tcp 192.168.10.150:54430->16.4.92.63:443: read: connection reset by peer`), t0.Add(time.Duration(i)*15*time.Second))
	}
	c.noteCheckIn(nil, t0.Add(147*time.Second))
	if len(c.events) != 1 || c.events[0].Type != "reconnected" || c.events[0].Release != "rel_1" {
		t.Fatalf("events: %+v", c.events)
	}
	m := c.events[0].Message
	for _, want := range []string{"after 2m27s", "10 check-in(s) failed", "connection reset by peer"} {
		if !strings.Contains(m, want) {
			t.Errorf("%q lacks %q", m, want)
		}
	}
	if strings.Contains(m, "https://") {
		t.Errorf("the address belongs in the log, not the event: %q", m)
	}
	// a success with nothing before it says nothing more
	c.noteCheckIn(nil, t0.Add(200*time.Second))
	if len(c.events) != 1 {
		t.Fatalf("events after a plain success: %+v", c.events)
	}
}

func TestErrTail(t *testing.T) {
	if got := errTail(`heartbeat: Post "https://c/v1": dial tcp: lookup c on 127.0.0.53:53: server misbehaving`); got != "lookup c on 127.0.0.53:53: server misbehaving" {
		t.Errorf("%q", got)
	}
	if got := errTail("plain"); got != "plain" {
		t.Errorf("%q", got)
	}
	if got := clip(strings.Repeat("a", 200), 120); len(got) > 122 || !strings.HasSuffix(got, "…") {
		t.Errorf("clip: %d", len(got))
	}
}

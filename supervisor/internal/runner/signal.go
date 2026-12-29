package runner

import (
	"strconv"
	"strings"
	"syscall"
)

// StopSignal reads an image's STOPSIGNAL: a name with or without SIG, a
// number, or SIGRTMIN+n. Empty or unreadable gives SIGTERM.
func StopSignal(spec string) syscall.Signal {
	s := strings.ToUpper(strings.TrimSpace(spec))
	if s == "" {
		return syscall.SIGTERM
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n < 65 {
		return syscall.Signal(n)
	}
	s = strings.TrimPrefix(s, "SIG")
	if rest, ok := strings.CutPrefix(s, "RTMIN"); ok {
		n := 0
		if rest != "" {
			v, err := strconv.Atoi(strings.TrimPrefix(rest, "+"))
			if err != nil || v < 0 || v > 30 {
				return syscall.SIGTERM
			}
			n = v
		}
		return syscall.Signal(34 + n)
	}
	switch s {
	case "HUP":
		return syscall.SIGHUP
	case "INT":
		return syscall.SIGINT
	case "QUIT":
		return syscall.SIGQUIT
	case "KILL":
		return syscall.SIGKILL
	case "USR1":
		return syscall.Signal(10)
	case "USR2":
		return syscall.Signal(12)
	case "TERM":
		return syscall.SIGTERM
	case "WINCH":
		return syscall.Signal(28)
	}
	return syscall.SIGTERM
}

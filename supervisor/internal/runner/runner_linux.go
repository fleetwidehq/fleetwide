//go:build linux

// Package runner starts the unpacked application as a child process with the
// image's entrypoint, cmd, env, working directory and user, forwards signals
// and reports its exit code. By the time Start is called the container's root
// filesystem is the vendor image.
package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/imagecfg"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/passwd"
)

// Options for Start.
type Options struct {
	Root     string // filesystem root the app lives in ("/" for overwrite mode)
	CmdOver  []string
	Log      func(format string, args ...any)
	SkipUser bool // do not drop privileges even if the image sets USER
	// Stdout / Stderr, when set, receive a copy of the app's output in
	// addition to the container's own stdout/stderr (live log streaming).
	Stdout, Stderr io.Writer
}

// Proc is a running (or exited) application process.
type Proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	mu   sync.Mutex
	code int
	sig  syscall.Signal // signal that terminated the main child, 0 when it exited
	// group is set when the application leads its own process group, so
	// what it leaves behind can be found and stopped.
	group bool
	err   error
	log   func(string, ...any)
}

// Start launches the application and begins reaping. Returns once the
// process is running. Only one Proc should be alive at a time: as PID 1 the
// reaper collects every child in the container.
func Start(rt imagecfg.Runtime, opts Options) (*Proc, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	if opts.Root != "/" {
		return nil, errors.New("runner: only Root=\"/\" (extract-over-root) is implemented; chroot cannot provide /proc and /sys without CAP_SYS_ADMIN")
	}
	argv := rt.Argv(opts.CmdOver)
	if len(argv) == 0 {
		return nil, errors.New("image has no entrypoint or cmd and none was given")
	}

	env := AppEnv(rt.Env)
	bin, err := LookPath(argv[0], env, rt.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("entrypoint %q: %w", argv[0], err)
	}

	cmd := exec.Command(bin, argv[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if opts.Stdout != nil {
		cmd.Stdout = io.MultiWriter(os.Stdout, opts.Stdout)
	}
	if opts.Stderr != nil {
		cmd.Stderr = io.MultiWriter(os.Stderr, opts.Stderr)
	}
	if rt.WorkingDir != "" {
		if err := os.MkdirAll(rt.WorkingDir, 0o755); err == nil {
			cmd.Dir = rt.WorkingDir
		} else {
			opts.Log("warn: workdir %s: %v", rt.WorkingDir, err)
		}
	}
	var attr *syscall.SysProcAttr
	if rt.User != "" && !opts.SkipUser && os.Geteuid() == 0 {
		uid, gid, err := resolveUser(rt.User)
		if err != nil {
			return nil, fmt.Errorf("USER %q: %w", rt.User, err)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, NoSetGroups: true}}
		attr = cmd.SysProcAttr
		if cur, ok := envValue(cmd.Env, "HOME"); !ok || cur == "/root" {
			if home := homeFor(uid); home != "" {
				cmd.Env = withEnv(cmd.Env, "HOME", home)
			}
		}
		opts.Log("running as uid=%d gid=%d", uid, gid)
	}

	// Its own process group, unless it shares a terminal with this process:
	// a background group that reads the terminal would be stopped.
	group := !isTerminal(os.Stdin)
	if group {
		if attr == nil {
			attr = &syscall.SysProcAttr{}
			cmd.SysProcAttr = attr
		}
		attr.Setpgid = true
	}

	opts.Log("exec %s %q", bin, argv[1:])
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Proc{cmd: cmd, done: make(chan struct{}), log: opts.Log, group: group}
	go p.reap()
	return p, nil
}

// reap is the single wait4(-1) loop: as PID 1 the process must collect
// orphaned grandchildren too, and a separate cmd.Wait would race with it for
// the main child's status.
func (p *Proc) reap() {
	mainPid := p.cmd.Process.Pid
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			p.finish(0, fmt.Errorf("wait4: %w", err))
			return
		}
		if pid != mainPid {
			handOver(pid, ws) // a check's or hook's command, or an orphan
			continue
		}
		switch {
		case ws.Exited():
			p.finish(ws.ExitStatus(), nil)
			return
		case ws.Signaled():
			p.mu.Lock()
			p.sig = ws.Signal()
			p.mu.Unlock()
			p.finish(128+int(ws.Signal()), nil)
			return
		}
	}
}

func (p *Proc) finish(code int, err error) {
	p.mu.Lock()
	p.code, p.err = code, err
	p.mu.Unlock()
	close(p.done)
}

// Signaled reports the signal that killed the main child (0 if it exited on
// its own or is still running).
func (p *Proc) Signaled() syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sig
}

// Pid of the main child.
func (p *Proc) Pid() int { return p.cmd.Process.Pid }

// Done is closed when the main child has exited.
func (p *Proc) Done() <-chan struct{} { return p.done }

// Running reports whether the main child is still alive.
func (p *Proc) Running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Exit returns the exit code once Done is closed.
func (p *Proc) Exit() (int, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.err
}

// Signal forwards a signal to the main child.
func (p *Proc) Signal(sig os.Signal) error {
	if !p.Running() {
		return nil
	}
	return p.cmd.Process.Signal(sig)
}

// Stop sends stopSig (SIGTERM when nil) to the application, waits up to
// timeout, then SIGKILLs it. Processes it started and left behind are sent
// stopSig in turn, given what is left of the timeout (two seconds at
// least), and killed.
func (p *Proc) Stop(stopSig os.Signal, timeout time.Duration) (int, error) {
	if stopSig == nil {
		stopSig = syscall.SIGTERM
	}
	if !p.Running() {
		p.sweep(stopSig, 2*time.Second)
		return p.Exit()
	}
	deadline := time.Now().Add(timeout)
	_ = p.cmd.Process.Signal(stopSig)
	select {
	case <-p.done:
	case <-time.After(timeout):
		p.log("stop: %v timed out after %s, sending SIGKILL", stopSig, timeout)
		if p.group {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		} else {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	}
	left := time.Until(deadline)
	if left < 2*time.Second {
		left = 2 * time.Second
	}
	p.sweep(stopSig, left)
	return p.Exit()
}

// sweep stops what the application left in its process group after it
// exited: stopSig, up to grace for them to go, then SIGKILL. The reaper has
// returned by now, so the exits are collected here.
func (p *Proc) sweep(stopSig os.Signal, grace time.Duration) {
	if !p.group {
		return
	}
	pgid := p.cmd.Process.Pid
	collect := func() {
		for {
			var ws syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
			if pid <= 0 || err != nil {
				return
			}
			handOver(pid, ws)
		}
	}
	alive := func() bool { collect(); return syscall.Kill(-pgid, 0) == nil }
	if !alive() {
		return
	}
	sig, _ := stopSig.(syscall.Signal)
	if sig == 0 {
		sig = syscall.SIGTERM
	}
	p.log("stop: the application left processes behind; sending them signal %d", int(sig))
	_ = syscall.Kill(-pgid, sig)
	for end := time.Now().Add(grace); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if !alive() {
			return
		}
	}
	p.log("stop: processes still running after %s, sending SIGKILL", grace.Round(time.Second))
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end) && alive(); time.Sleep(20 * time.Millisecond) {
	}
}

// isTerminal reports whether f answers a terminal request.
func isTerminal(f *os.File) bool {
	var termios [64]byte
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&termios[0])))
	return errno == 0
}

// Run is Start + wait, for the simple `run` path.
func Run(rt imagecfg.Runtime, opts Options) (int, error) {
	p, err := Start(rt, opts)
	if err != nil {
		return 0, err
	}
	return p.Exit()
}

// UserIDs is the uid and gid an image's USER runs as.
func UserIDs(spec string) (int, int, error) {
	uid, gid, err := resolveUser(spec)
	return int(uid), int(gid), err
}

// resolveUser parses "uid", "uid:gid", "name", "name:group" against the
// unpacked rootfs's /etc/passwd and /etc/group.
func resolveUser(spec string) (uint32, uint32, error) {
	pw, err := os.Open("/etc/passwd")
	if err != nil {
		pw = nil
	} else {
		defer pw.Close()
	}
	var gr io.Reader
	if g, err := os.Open("/etc/group"); err == nil {
		defer g.Close()
		gr = g
	}
	var pwr io.Reader
	if pw != nil {
		pwr = pw
	}
	return passwd.Lookup(pwr, gr, spec)
}

func homeFor(uid uint32) string {
	f, err := os.Open("/etc/passwd")
	if err != nil {
		return ""
	}
	defer f.Close()
	return passwd.Home(f, uid)
}

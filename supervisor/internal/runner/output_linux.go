//go:build linux

package runner

import (
	"bytes"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// As PID 1 the reaper collects every child, including the commands of exec
// health checks and file hooks, whose own wait then finds nothing. Output
// registers such a command so the reaper hands its status over.
var (
	reapMu  sync.Mutex
	waiters = map[int]chan syscall.WaitStatus{}
)

// handOver gives a reaped child's status to the Output call that started
// it, and reports whether there was one.
func handOver(pid int, ws syscall.WaitStatus) bool {
	reapMu.Lock()
	ch := waiters[pid]
	delete(waiters, pid)
	reapMu.Unlock()
	if ch == nil {
		return false
	}
	ch <- ws
	return true
}

// Output runs cmd to completion and returns what it wrote to stdout and
// stderr. The error is nil for exit status 0, whoever collected the status.
func Output(cmd *exec.Cmd) ([]byte, error) {
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	reapMu.Lock()
	if err := cmd.Start(); err != nil {
		reapMu.Unlock()
		return nil, err
	}
	pid := cmd.Process.Pid
	ch := make(chan syscall.WaitStatus, 1)
	waiters[pid] = ch
	reapMu.Unlock()

	err := cmd.Wait()
	if cmd.ProcessState != nil {
		// this call collected it
		reapMu.Lock()
		delete(waiters, pid)
		reapMu.Unlock()
		return buf.Bytes(), err
	}
	// the reaper collected it
	select {
	case ws := <-ch:
		switch {
		case ws.Exited() && ws.ExitStatus() == 0:
			return buf.Bytes(), nil
		case ws.Exited():
			return buf.Bytes(), fmt.Errorf("exit status %d", ws.ExitStatus())
		case ws.Signaled():
			return buf.Bytes(), fmt.Errorf("signal: %v", ws.Signal())
		}
		return buf.Bytes(), fmt.Errorf("wait status %d", ws)
	case <-time.After(2 * time.Second):
		reapMu.Lock()
		delete(waiters, pid)
		reapMu.Unlock()
		return buf.Bytes(), err
	}
}

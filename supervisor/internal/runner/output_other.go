//go:build !linux

package runner

import "os/exec"

// Output runs cmd to completion and returns what it wrote to stdout and
// stderr.
func Output(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }

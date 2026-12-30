//go:build linux

package fleet

import "syscall"

// syncFilesystems flushes every filesystem's pending writes to disk.
func syncFilesystems() { syscall.Sync() }

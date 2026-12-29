//go:build !linux

package fleet

// syncFilesystems does nothing off Linux, where no release is written.
func syncFilesystems() {}

package supervise

import (
	"os"
	"path/filepath"
	"strings"
)

// Console-delivered environment is also written to files so that scripts,
// cron jobs and `docker exec` shells can use it. A container's exec
// environment is fixed by Docker at creation time, so files are the only
// way to reach processes the supervisor did not start.
const (
	EnvFile     = "/run/fleetwide/env"              // NAME=VALUE lines: `set -a; . /run/fleetwide/env`
	EnvProfile  = "/etc/profile.d/fleetwide-env.sh" // exports, sourced by login shells (`sh -l`, `bash -l`)
	EnvDir      = "/run/fleetwide/env.d"            // one file per variable (systemd/envdir style)
	envFileMode = 0o600
)

// WriteEnvFiles (re)writes the env files from NAME=VALUE pairs. EnvFile and
// EnvDir are given to uid and gid when uid is not negative; the profile
// file stays root's. In EnvFile a value with anything but plain characters
// is single-quoted. Errors are returned but callers treat them as
// non-fatal: the app already has the env.
func WriteEnvFiles(vars []string, uid, gid int) error {
	os.MkdirAll(filepath.Dir(EnvFile), 0o755)
	os.MkdirAll(filepath.Dir(EnvProfile), 0o755)
	os.RemoveAll(EnvDir)
	os.MkdirAll(EnvDir, 0o700)
	var plain, prof strings.Builder
	prof.WriteString("# Written by fleetwide-supervisor: environment delivered by the console for the current release.\n")
	for _, kv := range vars {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if envValueSafe(v) {
			plain.WriteString(k + "=" + v + "\n")
		} else {
			plain.WriteString(k + "=" + shellQuote(v) + "\n")
		}
		prof.WriteString("export " + k + "=" + shellQuote(v) + "\n")
		f := filepath.Join(EnvDir, k)
		os.WriteFile(f, []byte(v), envFileMode)
		own(f, uid, gid)
	}
	own(EnvDir, uid, gid)
	os.Remove(EnvFile) // a new file, so an earlier owner does not stay
	if err := os.WriteFile(EnvFile, []byte(plain.String()), envFileMode); err != nil {
		return err
	}
	own(EnvFile, uid, gid)
	return os.WriteFile(EnvProfile, []byte(prof.String()), envFileMode)
}

func own(path string, uid, gid int) {
	if uid >= 0 && os.Geteuid() == 0 {
		os.Chown(path, uid, gid)
	}
}

// envValueSafe reports whether v reads the same quoted or not, in a shell
// and in a plain NAME=VALUE reader.
func envValueSafe(v string) bool {
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_@%+=:,./-", r):
		default:
			return false
		}
	}
	return true
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

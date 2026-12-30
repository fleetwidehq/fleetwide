package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// DefaultPath is searched when neither the image nor the container sets PATH.
const DefaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

var (
	baseMu sync.Mutex
	// base is the environment the container was started with, taken once
	// before anything in this process changes its own.
	base = os.Environ()
)

// BaseEnv returns the environment the container was started with.
func BaseEnv() []string {
	baseMu.Lock()
	defer baseMu.Unlock()
	return append([]string(nil), base...)
}

// SetBaseEnv replaces the container environment used for every later start.
func SetBaseEnv(env []string) {
	baseMu.Lock()
	base = append([]string(nil), env...)
	baseMu.Unlock()
}

// ForgetImageEnv removes from the container environment every NAME=VALUE
// pair that is exactly one of image's. A baked or embedded image carries the
// application image's ENV as its own, so those pairs came from the image,
// not from whoever started the container.
func ForgetImageEnv(image []string) {
	drop := map[string]bool{}
	for _, kv := range image {
		drop[kv] = true
	}
	baseMu.Lock()
	kept := base[:0:0]
	for _, kv := range base {
		if !drop[kv] {
			kept = append(kept, kv)
		}
	}
	base = kept
	baseMu.Unlock()
}

// AppEnv is the environment an application process gets: release (the
// image's ENV with the console's variables over it), then the container's
// own on top. PATH and HOME from the release win, and FLEETWIDE_* names from
// the container are left out.
func AppEnv(release []string) []string {
	return mergeEnv(release, BaseEnv())
}

func mergeEnv(image, proc []string) []string {
	m := map[string]string{}
	var order []string
	set := func(kv string) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return
		}
		if _, seen := m[k]; !seen {
			order = append(order, k)
		}
		m[k] = v
	}
	for _, kv := range image {
		set(kv)
	}
	for _, kv := range proc {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "FLEETWIDE_") {
			continue
		}
		if k == "PATH" || k == "HOME" {
			if _, fromImage := m[k]; fromImage {
				continue
			}
		}
		set(kv)
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+m[k])
	}
	return out
}

// envValue returns the last value of name in env.
func envValue(env []string, name string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// withEnv returns env with name set to value, replacing an existing entry.
func withEnv(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != name {
			out = append(out, kv)
		}
	}
	return append(out, name+"="+value)
}

// LookPath finds the program name the way a container runtime does for an
// entrypoint: a name with a slash is taken relative to dir, any other name
// is searched in the PATH of env (DefaultPath when it has none), relative
// PATH entries counting from dir.
func LookPath(name string, env []string, dir string) (string, error) {
	if dir == "" {
		dir = "/"
	}
	if name == "" {
		return "", errors.New("empty program name")
	}
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if err := executable(p); err != nil {
			return "", fmt.Errorf("%s: %w", p, err)
		}
		return p, nil
	}
	path, ok := envValue(env, "PATH")
	if !ok || path == "" {
		path = DefaultPath
	}
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			d = "."
		}
		if !filepath.IsAbs(d) {
			d = filepath.Join(dir, d)
		}
		p := filepath.Join(d, name)
		if executable(p) == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("not found in PATH=%s", path)
}

func executable(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("is a directory")
	}
	if st.Mode()&0o111 == 0 {
		return errors.New("permission denied")
	}
	return nil
}

// Shadowed lists the names in vars that the container's own environment
// sets to another value: the application gets the container's.
func Shadowed(vars []string) []string {
	own := map[string]string{}
	for _, kv := range BaseEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			own[k] = v
		}
	}
	var out []string
	for _, kv := range vars {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "PATH" || k == "HOME" || strings.HasPrefix(k, "FLEETWIDE_") {
			continue
		}
		if o, set := own[k]; set && o != v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

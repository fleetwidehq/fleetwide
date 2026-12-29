package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setBase(t *testing.T, env ...string) {
	t.Helper()
	old := BaseEnv()
	SetBaseEnv(env)
	t.Cleanup(func() { SetBaseEnv(old) })
}

func join(env []string) string { return strings.Join(env, ",") }

// A second start with changed console values gets exactly those values: the
// first start leaves nothing behind in the supervisor.
func TestAppEnvFollowsEachStart(t *testing.T) {
	setBase(t, "SITE=3rd-mile", "FLEETWIDE_KEY=secret", "PATH=/host/bin", "HOME=/root")
	before := os.Environ()

	first := AppEnv([]string{"PATH=/app/bin", "MODE=a", "GONE=1"})
	if got := join(first); got != "PATH=/app/bin,MODE=a,GONE=1,SITE=3rd-mile,HOME=/root" {
		t.Fatalf("first start: %s", got)
	}
	second := AppEnv([]string{"PATH=/app/bin", "MODE=b"})
	if got := join(second); got != "PATH=/app/bin,MODE=b,SITE=3rd-mile,HOME=/root" {
		t.Fatalf("second start: %s", got)
	}
	if join(before) != join(os.Environ()) {
		t.Fatal("building an application environment changed the supervisor's own")
	}
}

// The container's own value wins over the release's, except PATH and HOME.
func TestAppEnvPrecedence(t *testing.T) {
	setBase(t, "MODE=container", "PATH=/host/bin", "HOME=/root")
	got := join(AppEnv([]string{"MODE=console", "PATH=/app/bin", "HOME=/data"}))
	if got != "MODE=container,PATH=/app/bin,HOME=/data" {
		t.Fatalf("got %s", got)
	}
	setBase(t, "PATH=/host/bin")
	if got := join(AppEnv([]string{"MODE=console"})); got != "MODE=console,PATH=/host/bin" {
		t.Fatalf("no PATH in the release: %s", got)
	}
}

// A baked image's own ENV is not the container's: the console can override
// it, while what the operator passed still wins.
func TestForgetImageEnv(t *testing.T) {
	setBase(t, "MODE=image", "REGION=image", "SITE=operator", "FLEETWIDE_BAKED=1")
	ForgetImageEnv([]string{"MODE=image", "REGION=other"})
	if got := join(BaseEnv()); got != "REGION=image,SITE=operator,FLEETWIDE_BAKED=1" {
		t.Fatalf("base: %s", got)
	}
	got := join(AppEnv([]string{"MODE=console", "REGION=console"}))
	if got != "MODE=console,REGION=image,SITE=operator" {
		t.Fatalf("app: %s", got)
	}
}

func TestLookPath(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string, mode os.FileMode) string {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	imageBin := mk("image/bin/pg_isready", 0o755)
	work := filepath.Join(root, "app")
	server := mk("app/server", 0o755)
	tool := mk("app/tools/run", 0o755)
	mk("image/bin/notexec", 0o644)
	os.MkdirAll(filepath.Join(root, "image/bin/adir"), 0o755)

	env := []string{"PATH=" + filepath.Join(root, "image/bin") + ":tools"}
	cases := []struct {
		name, dir, want string
		env             []string
	}{
		{"pg_isready", work, imageBin, env},
		{"./server", work, server, env},
		{"tools/run", work, tool, env},
		{"run", work, tool, env}, // a relative PATH entry counts from the working directory
		{server, "/", server, nil},
	}
	for _, tc := range cases {
		got, err := LookPath(tc.name, tc.env, tc.dir)
		if err != nil || got != tc.want {
			t.Errorf("LookPath(%q in %s) = %q, %v; want %q", tc.name, tc.dir, got, err, tc.want)
		}
	}
	for _, name := range []string{"missing", "notexec", "adir", "./missing", ""} {
		if got, err := LookPath(name, env, work); err == nil {
			t.Errorf("LookPath(%q) = %q, want an error", name, got)
		}
	}
	if _, err := LookPath("missing", env, work); err == nil || !strings.Contains(err.Error(), "image/bin") {
		t.Errorf("the error should name the PATH searched: %v", err)
	}
	if _, err := LookPath("fleetwide-no-such-program", nil, "/"); err == nil || !strings.Contains(err.Error(), DefaultPath) {
		t.Errorf("without a PATH the default is searched: %v", err)
	}
}

func TestWithEnv(t *testing.T) {
	got := join(withEnv([]string{"A=1", "HOME=/root", "B=2"}, "HOME", "/home/app"))
	if got != "A=1,B=2,HOME=/home/app" {
		t.Fatalf("got %s", got)
	}
	if v, ok := envValue([]string{"HOME=/a", "HOME=/b"}, "HOME"); !ok || v != "/b" {
		t.Fatalf("envValue: %q %v", v, ok)
	}
}

func TestShadowed(t *testing.T) {
	old := BaseEnv()
	defer SetBaseEnv(old)
	SetBaseEnv([]string{"A=container", "B=same", "PATH=/x", "FLEETWIDE_KEY=k"})
	got := Shadowed([]string{"A=console", "B=same", "C=only-console", "PATH=/y", "FLEETWIDE_KEY=z"})
	if len(got) != 1 || got[0] != "A" {
		t.Fatalf("shadowed = %v, want [A]", got)
	}
}

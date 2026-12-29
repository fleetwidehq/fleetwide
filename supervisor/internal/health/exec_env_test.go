package health

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An exec check finds its command through the application's PATH and runs
// with the application's environment and working directory.
func TestExecCheckUsesAppEnv(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "image", "bin")
	work := filepath.Join(root, "app")
	os.MkdirAll(bin, 0o755)
	os.MkdirAll(work, 0o755)
	out := filepath.Join(root, "seen")
	script := "#!/bin/sh\necho \"$MODE $(pwd)\" > " + out + "\n"
	if err := os.WriteFile(filepath.Join(bin, "fw-probe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mode := "a"
	c := ExecCheck{Argv: []string{"fw-probe"}, Env: func() ([]string, string) {
		return []string{"PATH=" + bin + ":/usr/bin:/bin", "MODE=" + mode}, work
	}}
	for _, want := range []string{"a", "b"} {
		mode = want
		if err := c.Check(context.Background()); err != nil {
			t.Fatalf("check: %v", err)
		}
		b, _ := os.ReadFile(out)
		got := strings.Fields(string(b))
		if len(got) != 2 || got[0] != want || filepath.Base(got[1]) != "app" {
			t.Fatalf("the check saw %q, want MODE=%s in %s", b, want, work)
		}
	}
	if err := (ExecCheck{Argv: []string{"fw-probe"}}).Check(context.Background()); err == nil {
		t.Fatal("without the application's PATH the command should not be found")
	}
	missing := ExecCheck{Argv: []string{"fw-missing"}, Env: c.Env}
	if err := missing.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "PATH=") {
		t.Fatalf("a missing command should name the PATH searched: %v", err)
	}
}

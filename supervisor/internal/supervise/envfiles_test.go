package supervise

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestEnvValueSafe(t *testing.T) {
	for v, want := range map[string]bool{"": true, "abc-1.2_x": true, "http://h:80/p?x": false, "a b": false, "a'b": false, "$HOME": false, "a#b": false, "x=y,z": true} {
		if got := envValueSafe(v); got != want {
			t.Errorf("envValueSafe(%q) = %v", v, got)
		}
	}
}

// The env file read by a shell gives back every value as it was set.
func TestEnvFileReadsBackInAShell(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("writes under /run and /etc: needs root")
	}
	vars := []string{"PLAIN=abc", "SPACED=two words", "QUOTE=it's", "DOLLAR=$HOME and `id`", "HASH=a # b", "EMPTY="}
	if err := WriteEnvFiles(vars, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	defer WriteEnvFiles(nil, -1, -1)
	for _, kv := range vars {
		k, v, _ := strings.Cut(kv, "=")
		out, err := exec.Command("/bin/sh", "-c", "set -a; . "+EnvFile+"; printf %s \"$"+k+"\"").Output()
		if err != nil || string(out) != v {
			t.Errorf("%s read back as %q (%v), want %q", k, out, err, v)
		}
	}
	b, _ := os.ReadFile(EnvFile)
	if !strings.Contains(string(b), "PLAIN=abc\n") {
		t.Errorf("a plain value should stay unquoted:\n%s", b)
	}
	fi, err := os.Stat(EnvFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	if out, err := exec.Command("stat", "-c", "%u", EnvFile).Output(); err != nil || strings.TrimSpace(string(out)) != "65534" {
		t.Errorf("owner %q %v, want 65534", out, err)
	}
}

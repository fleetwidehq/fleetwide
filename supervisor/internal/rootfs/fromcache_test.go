package rootfs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/layercache"
	"github.com/fleetwidehq/fleetwide/supervisor/internal/registry"
)

// fetchAndForget pulls the test image, returns its saved record as it would
// be read back from disk, and the options for a second root on the same
// cache.
func fetchAndForget(t *testing.T) (*registry.Saved, Options, *Fetched) {
	t.Helper()
	ref, _ := testImage(t)
	opts := testOpts(t, t.TempDir())
	f, err := Fetch(context.Background(), ref, opts)
	if err != nil {
		t.Fatal(err)
	}
	saved := f.Image.Saved()
	if saved == nil {
		t.Fatal("a fetched image should have a record to save")
	}
	b, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var back registry.Saved
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	again := opts
	again.Root = t.TempDir()
	return &back, again, f
}

// With the record and the layers on disk the image is written again, the
// same tree and the same runtime, and the registry is never asked: its
// address is replaced with one nothing listens on.
func TestFromCacheNeedsNoRegistry(t *testing.T) {
	saved, opts, first := fetchAndForget(t)
	want, err := first.Apply()
	if err != nil {
		t.Fatal(err)
	}
	saved.Reference = "127.0.0.1:1/acme/app:1"

	f, err := FromCache(saved, opts)
	if err != nil {
		t.Fatalf("FromCache: %v", err)
	}
	if f.Image.Digest != first.Image.Digest || strings.Join(f.Layers(), ",") != strings.Join(first.Layers(), ",") {
		t.Fatalf("rebuilt image differs: %s %v", f.Image.Digest, f.Layers())
	}
	if strings.Join(f.Runtime.Argv(nil), " ") != strings.Join(first.Runtime.Argv(nil), " ") {
		t.Fatalf("runtime differs: %v", f.Runtime.Argv(nil))
	}
	got, err := f.Apply()
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if a, b := listing(t, want.Root), listing(t, got.Root); strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Fatalf("trees differ:\n%v\n%v", a, b)
	}
	if f.Image.Saved() != nil {
		t.Fatal("an image rebuilt from a record has nothing new to save")
	}
}

func TestFromCacheRefusesWhatItCannotTrust(t *testing.T) {
	t.Run("a layer is missing", func(t *testing.T) {
		saved, opts, first := fetchAndForget(t)
		os.Remove(filepath.Join(opts.Cache.Dir(), "blobs", "sha256", strings.TrimPrefix(first.Layers()[0], "sha256:")))
		if _, err := FromCache(saved, opts); !errors.Is(err, layercache.ErrMissing) {
			t.Fatalf("got %v, want ErrMissing", err)
		}
	})
	t.Run("a layer is damaged", func(t *testing.T) {
		saved, opts, first := fetchAndForget(t)
		p := filepath.Join(opts.Cache.Dir(), "blobs", "sha256", strings.TrimPrefix(first.Layers()[0], "sha256:"))
		os.Chmod(p, 0o644)
		if err := os.WriteFile(p, []byte("not the layer"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := FromCache(saved, opts); !errors.Is(err, layercache.ErrDigestMismatch) {
			t.Fatalf("got %v, want ErrDigestMismatch", err)
		}
		if opts.Cache.Has(first.Layers()[0]) {
			t.Fatal("the damaged layer should be gone, so the next pull replaces it")
		}
	})
	t.Run("the manifest was changed", func(t *testing.T) {
		saved, opts, _ := fetchAndForget(t)
		saved.Manifest = append([]byte(nil), saved.Manifest...)
		saved.Manifest[len(saved.Manifest)/2] ^= 1
		if _, err := FromCache(saved, opts); err == nil {
			t.Fatal("a manifest that does not hash to its digest was accepted")
		}
	})
	t.Run("the config was changed", func(t *testing.T) {
		saved, opts, _ := fetchAndForget(t)
		saved.Config = []byte(strings.Replace(string(saved.Config), "/usr/bin/app", "/usr/bin/evil", 1))
		if _, err := FromCache(saved, opts); err == nil {
			t.Fatal("a config that does not hash to the digest the manifest names was accepted")
		}
	})
	t.Run("another architecture", func(t *testing.T) {
		saved, opts, _ := fetchAndForget(t)
		opts.Platform.Arch = "riscv64"
		if _, err := FromCache(saved, opts); err == nil || !strings.Contains(err.Error(), "riscv64") {
			t.Fatalf("got %v, want a platform error", err)
		}
	})
}

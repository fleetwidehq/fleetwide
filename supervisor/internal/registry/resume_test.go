package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcr "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/layercache"
)

func TestStallReader(t *testing.T) {
	pr, pw := io.Pipe()
	go pw.Write([]byte("abc"))
	s := newStallReader(pr, 100*time.Millisecond)
	buf := make([]byte, 8)
	if n, err := s.Read(buf); n != 3 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	t0 := time.Now()
	_, err := s.Read(buf)
	if !errors.Is(err, ErrStalled) || time.Since(t0) > 2*time.Second {
		t.Fatalf("a read with no data should end as stalled: %v after %s", err, time.Since(t0))
	}
}

// The registry cuts the first layer download part way. The second pull
// asks only for the rest.
func TestPullResumesACutLayer(t *testing.T) {
	const cutAt = 30_000
	var mu sync.Mutex
	cut, ranges, layer := false, []string{}, ""
	inner := ggcr.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/sha256:") {
			mu.Lock()
			if layer != "" && strings.HasSuffix(r.URL.Path, layer) {
				ranges = append(ranges, r.Header.Get("Range"))
			}
			first := !cut && r.Header.Get("Range") == ""
			mu.Unlock()
			if first {
				rec := httptest.NewRecorder()
				inner.ServeHTTP(rec, r)
				if rec.Body.Len() > 2*cutAt {
					mu.Lock()
					cut = true
					mu.Unlock()
					w.Header().Set("Content-Length", rec.Header().Get("Content-Length"))
					w.WriteHeader(200)
					w.Write(rec.Body.Bytes()[:cutAt])
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					hj, _ := w.(http.Hijacker)
					conn, _, _ := hj.Hijack()
					conn.Close()
					return
				}
				for k, v := range rec.Header() {
					w.Header()[k] = v
				}
				w.WriteHeader(rec.Code)
				w.Write(rec.Body.Bytes())
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	img, err := random.Image(200_000, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := name.ParseReference(host+"/app:1", name.Insecure)
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	cache, err := layercache.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cf, _ := img.ConfigFile()
	p := Platform{OS: cf.OS, Arch: cf.Architecture}
	im, err := Resolve(ctx, host+"/app:1", p, Options{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	d := im.Layers[0].Digest
	mu.Lock()
	layer = d
	mu.Unlock()
	if err := im.Pull(ctx, cache, nil); err == nil {
		t.Fatal("the cut download should fail")
	}
	if got := cache.Partial(d); got != cutAt {
		t.Fatalf("kept %d bytes of the cut layer, want %d", got, cutAt)
	}
	mu.Lock()
	ranges = nil
	mu.Unlock()
	im, err = Resolve(ctx, host+"/app:1", p, Options{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := im.Pull(ctx, cache, nil); err != nil {
		t.Fatal(err)
	}
	if err := cache.Verify(d); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := fmt.Sprintf("bytes=30000-%d", im.Layers[0].Size-1); len(ranges) != 1 || ranges[0] != want {
		t.Fatalf("the second pull should ask once, for the rest: %q", ranges)
	}
}

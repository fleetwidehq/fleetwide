package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/fleetwidehq/fleetwide/supervisor/internal/progress"
)

// ErrStalled is returned by a download that received nothing for
// StallTimeout.
var ErrStalled = errors.New("download stalled")

// StallTimeout is how long a layer download may go without a byte.
var StallTimeout = 60 * time.Second

// stallReader fails a read that waits longer than timeout for data, by
// closing the stream under it.
type stallReader struct {
	rc      io.ReadCloser
	timeout time.Duration
	timer   *time.Timer
	mu      sync.Mutex
	stalled bool
}

func newStallReader(rc io.ReadCloser, timeout time.Duration) *stallReader {
	s := &stallReader{rc: rc, timeout: timeout}
	s.timer = time.AfterFunc(timeout, func() {
		s.mu.Lock()
		s.stalled = true
		s.mu.Unlock()
		rc.Close()
	})
	return s
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if n > 0 {
		s.timer.Reset(s.timeout)
	}
	if err != nil && err != io.EOF {
		s.mu.Lock()
		stalled := s.stalled
		s.mu.Unlock()
		if stalled {
			return n, fmt.Errorf("%w: no data for %s", ErrStalled, s.timeout)
		}
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.timer.Stop()
	return s.rc.Close()
}

// blobFrom asks the registry for a blob of size bytes from byte offset on. It returns the
// stream and where it starts: offset, or 0 when the registry sent the whole
// blob.
func (im *Image) blobFrom(ctx context.Context, digest string, offset, size int64) (io.ReadCloser, int64, error) {
	if offset >= size {
		return nil, 0, fmt.Errorf("blob %s: %d bytes kept of %d", digest, offset, size)
	}
	repo := im.repo
	auth, err := Keychain(im.opts.Auth).Resolve(repo)
	if err != nil {
		return nil, 0, err
	}
	base := remote.DefaultTransport
	if im.opts.SkipVerify {
		base = SkipVerifyTransport()
	}
	tr, err := transport.NewWithContext(ctx, repo.Registry, auth, base, []string{repo.Scope(transport.PullScope)})
	if err != nil {
		return nil, 0, err
	}
	u := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", repo.Registry.Scheme(), repo.RegistryStr(), repo.RepositoryStr(), digest)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, size-1))
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		return resp.Body, offset, nil
	case http.StatusOK:
		return resp.Body, 0, nil
	}
	resp.Body.Close()
	return nil, 0, fmt.Errorf("blob %s from byte %d: %s", digest, offset, resp.Status)
}

// counted wraps a layer stream with the stall timeout and the progress
// count, keeping its Close.
func counted(rc io.ReadCloser, rep progress.Reporter) io.ReadCloser {
	sr := newStallReader(rc, StallTimeout)
	return struct {
		io.Reader
		io.Closer
	}{progress.Wrap(sr, rep), sr}
}

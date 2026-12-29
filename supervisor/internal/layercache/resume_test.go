package layercache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
)

type cutReader struct {
	r    io.Reader
	left int
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("connection reset")
	}
	if len(p) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= n
	return n, err
}

func blob(n int) ([]byte, string) {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	s := sha256.Sum256(b)
	return b, "sha256:" + hex.EncodeToString(s[:])
}

// A download cut off part way is picked up from the byte it stopped at.
func TestPutResumablePicksUpWhereItStopped(t *testing.T) {
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, digest := blob(100_000)
	_, err = c.PutResumable(digest, func(off int64) (io.ReadCloser, int64, error) {
		if off != 0 {
			t.Fatalf("first attempt asked for byte %d", off)
		}
		return io.NopCloser(&cutReader{r: bytes.NewReader(data), left: 40_000}), 0, nil
	})
	if err == nil || c.Has(digest) {
		t.Fatalf("a cut download should fail and store nothing: %v", err)
	}
	if got := c.Partial(digest); got != 40_000 {
		t.Fatalf("kept %d bytes, want 40000", got)
	}
	n, err := c.PutResumable(digest, func(off int64) (io.ReadCloser, int64, error) {
		if off != 40_000 {
			t.Fatalf("second attempt asked for byte %d", off)
		}
		return io.NopCloser(bytes.NewReader(data[off:])), off, nil
	})
	if err != nil || n != 60_000 || !c.Has(digest) {
		t.Fatalf("resume: n=%d err=%v has=%v", n, err, c.Has(digest))
	}
	if err := c.Verify(digest); err != nil {
		t.Fatal(err)
	}
	if c.Partial(digest) != 0 {
		t.Fatal("the part file should be gone")
	}
}

// A source that cannot serve the rest sends everything; the kept part is
// dropped, not prepended.
func TestPutResumableStartsOverWhenTheSourceSendsEverything(t *testing.T) {
	c, _ := Open(t.TempDir())
	data, digest := blob(50_000)
	c.PutResumable(digest, func(int64) (io.ReadCloser, int64, error) {
		return io.NopCloser(&cutReader{r: bytes.NewReader(data), left: 10_000}), 0, nil
	})
	if _, err := c.PutResumable(digest, func(int64) (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(data)), 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Verify(digest); err != nil {
		t.Fatal(err)
	}
}

// A kept part that turns out wrong is discarded with the failed blob.
func TestPutResumableDiscardsABadPart(t *testing.T) {
	c, _ := Open(t.TempDir())
	data, digest := blob(50_000)
	bad := append([]byte{}, data...)
	bad[5] ^= 0xff
	c.PutResumable(digest, func(int64) (io.ReadCloser, int64, error) {
		return io.NopCloser(&cutReader{r: bytes.NewReader(bad), left: 10_000}), 0, nil
	})
	_, err := c.PutResumable(digest, func(off int64) (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(data[off:])), off, nil
	})
	if !errors.Is(err, ErrDigestMismatch) || c.Has(digest) || c.Partial(digest) != 0 {
		t.Fatalf("err=%v has=%v part=%d", err, c.Has(digest), c.Partial(digest))
	}
	if _, err := c.PutResumable(digest, func(off int64) (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(data[off:])), off, nil
	}); err != nil || !c.Has(digest) {
		t.Fatalf("the next attempt should start clean: %v", err)
	}
}

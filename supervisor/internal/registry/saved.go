package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// Saved is what describes a resolved image without its layers: the platform
// manifest and the config exactly as the registry served them. With the
// layers in the cache it is enough to write the image again with no
// registry.
type Saved struct {
	Reference   string   `json:"reference"`
	Digest      string   `json:"digest"` // of Manifest
	IndexDigest string   `json:"index_digest,omitempty"`
	Platform    Platform `json:"platform"`
	Manifest    []byte   `json:"manifest"`
	Config      []byte   `json:"config"`
}

// ErrNotCached is returned when an image rebuilt from a Saved record needs a
// layer the cache does not hold.
var ErrNotCached = errors.New("layer not in the cache")

// Saved returns the record to keep for im, or nil when im was itself built
// from one.
func (im *Image) Saved() *Saved {
	if im == nil || len(im.rawManifest) == 0 || len(im.rawConfig) == 0 {
		return nil
	}
	return &Saved{Reference: im.Reference, Digest: im.Digest, IndexDigest: im.IndexDigest, Platform: im.Platform, Manifest: im.rawManifest, Config: im.rawConfig}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// FromSaved rebuilds the image s describes for platform p. The manifest must
// hash to s.Digest and the config to the digest the manifest names, and the
// config must be for p; nothing is read from a registry. The result can be
// applied once its layers are in the cache, and cannot pull.
func FromSaved(s *Saved, p Platform) (*Image, error) {
	if s == nil {
		return nil, errors.New("no saved image")
	}
	if got := sha256Hex(s.Manifest); got != s.Digest {
		return nil, fmt.Errorf("saved manifest reads as %s, want %s", got, s.Digest)
	}
	m, err := v1.ParseManifest(bytes.NewReader(s.Manifest))
	if err != nil {
		return nil, fmt.Errorf("saved manifest: %w", err)
	}
	if got := sha256Hex(s.Config); got != m.Config.Digest.String() {
		return nil, fmt.Errorf("saved config reads as %s, the manifest names %s", got, m.Config.Digest)
	}
	cfg, err := v1.ParseConfigFile(bytes.NewReader(s.Config))
	if err != nil {
		return nil, fmt.Errorf("saved config: %w", err)
	}
	if cfg.OS != p.OS || cfg.Architecture != p.Arch {
		return nil, fmt.Errorf("saved image is %s/%s, this container is %s", cfg.OS, cfg.Architecture, p)
	}
	if len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return nil, fmt.Errorf("saved image has %d layers but %d filesystem diff ids", len(m.Layers), len(cfg.RootFS.DiffIDs))
	}
	out := &Image{Reference: s.Reference, Digest: s.Digest, IndexDigest: s.IndexDigest, Platform: p, Config: cfg}
	for i, l := range m.Layers {
		out.Layers = append(out.Layers, LayerInfo{Digest: l.Digest.String(), DiffID: cfg.RootFS.DiffIDs[i].String(), MediaType: string(l.MediaType), Size: l.Size, FromCache: true})
	}
	return out, nil
}

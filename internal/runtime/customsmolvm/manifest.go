package customsmolvm

import (
	"encoding/json"
	"io"
	"os"

	rt "sandbox-platform/internal/runtime"
)

// LoadManifest reads the operator-pinned manifest for durable route registration.
func (r Route) LoadManifest() (json.RawMessage, error) {
	f, err := os.Open(r.Manifest)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if err := r.VerifyManifest(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// VerifyManifest validates the manifest against this route's digest and reader.
func (r Route) VerifyManifest(raw json.RawMessage) error {
	return rt.VerifyBundleManifest(raw, r.Bundle, r.Reader)
}

// MeasuredSystemDiskBytes returns the uncompressed size of the image named in
// this bundle's pinned managed acceptance record. Locally imported images can
// have a different digest and must be measured at the Worker.
func (r Route) MeasuredSystemDiskBytes(digest string) uint64 {
	raw, err := r.LoadManifest()
	if err != nil {
		return 0
	}
	var manifest struct {
		Artifacts []releaseArtifact `json:"artifacts"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return 0
	}
	data, _, err := r.readReleaseArtifact(manifest.Artifacts, managedAcceptance, 64<<10)
	if err != nil {
		return 0
	}
	var disk struct {
		Digest string `json:"system_disk_sha256"`
		Bytes  uint64 `json:"system_disk_bytes"`
	}
	if json.Unmarshal(data, &disk) != nil || disk.Digest != digest || !validDigest(digest) {
		return 0
	}
	return disk.Bytes
}

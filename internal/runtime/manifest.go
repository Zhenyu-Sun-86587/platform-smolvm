package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// VerifyBundleManifest validates the exact pinned digest and reader on already-read bytes.
func VerifyBundleManifest(raw json.RawMessage, bundle, reader string) error {
	const limit = 16 << 20
	if len(raw) > limit || !json.Valid(raw) {
		return fmt.Errorf("invalid RuntimeBundle/1 manifest")
	}
	var manifest struct {
		Schema       string
		Platform     string
		BundleDigest string `json:"bundle_digest"`
		Contracts    struct {
			StateReader string `json:"state_reader_id"`
		}
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if manifest.Schema != "RuntimeBundle/1" || manifest.Platform != "linux-x86_64" ||
		manifest.BundleDigest != bundle || manifest.Contracts.StateReader != reader {
		return fmt.Errorf("RuntimeBundle/1 manifest differs from configured digest and reader")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil {
		return err
	}
	delete(payload, "bundle_digest")
	delete(payload, "signature")
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n"))))
	if digest != bundle {
		return fmt.Errorf("RuntimeBundle/1 manifest digest mismatch")
	}
	return nil
}

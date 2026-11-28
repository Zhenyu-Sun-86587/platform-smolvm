// Package storage verifies and transfers immutable captured content.
package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

const (
	manifestSchema = "ImmutableClosure/1"
	manifestLimit  = 32 << 20
	maxObjectBytes = 5 << 40
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	memberPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

	ErrMissing      = errors.New("closure object is missing")
	ErrDigest       = errors.New("closure content digest or length differs")
	ErrConflict     = errors.New("immutable closure conflicts with an existing copy")
	ErrIncompatible = errors.New("closure Bundle or reader is incompatible")
	ErrInvalid      = errors.New("invalid immutable closure")
	ErrRange        = errors.New("invalid immutable object range")
	ErrUnavailable  = errors.New("closure backend unavailable")
)

type Member struct {
	Bytes  int64  `json:"bytes"`
	Digest string `json:"digest"`
}

type Manifest struct {
	Schema          string            `json:"schema"`
	BundleDigest    string            `json:"bundle_digest"`
	ReaderID        string            `json:"reader_id"`
	DiskGenerations []string          `json:"disk_generations"`
	Members         map[string]Member `json:"members"`
}

// Ref is the externally pinned identity of an immutable closure.
type Ref struct {
	ClosureDigest   string   `json:"closure_digest"`
	BundleDigest    string   `json:"bundle_digest"`
	ReaderID        string   `json:"reader_id"`
	DiskGenerations []string `json:"disk_generations"`
}

func NewManifest(bundle, reader string, generations []string, members map[string]Member) (Manifest, error) {
	manifest := Manifest{
		Schema: manifestSchema, BundleDigest: bundle, ReaderID: reader,
		DiskGenerations: append([]string{}, generations...), Members: make(map[string]Member, len(members)),
	}
	slices.Sort(manifest.DiskGenerations)
	manifest.DiskGenerations = slices.Compact(manifest.DiskGenerations)
	for name, member := range members {
		manifest.Members[name] = member
	}
	return manifest, manifest.validate()
}

func (m Manifest) Ref() (Ref, error) {
	raw, err := m.encode()
	if err != nil {
		return Ref{}, err
	}
	return m.reference(digest(raw)), nil
}

func (m Manifest) reference(id string) Ref {
	return Ref{id, m.BundleDigest, m.ReaderID, append([]string{}, m.DiskGenerations...)}
}

func (m Manifest) encode() ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, errors.Join(ErrInvalid, err)
	}
	if len(raw) > manifestLimit {
		return nil, fmt.Errorf("%w: manifest exceeds size limit", ErrInvalid)
	}
	return raw, nil
}

func (m Manifest) validate() error {
	if m.Schema != manifestSchema {
		return fmt.Errorf("%w: closure encoding", ErrIncompatible)
	}
	if !validDigest(m.BundleDigest) || !validReader(m.ReaderID) {
		return fmt.Errorf("%w: invalid Bundle or reader identity", ErrIncompatible)
	}
	if m.DiskGenerations == nil || !slices.IsSorted(m.DiskGenerations) || len(m.Members) == 0 {
		return ErrInvalid
	}
	for i, id := range m.DiskGenerations {
		if !validID(id) || (i > 0 && m.DiskGenerations[i-1] == id) {
			return fmt.Errorf("%w: invalid disk generation set", ErrInvalid)
		}
	}
	var total int64
	for name, member := range m.Members {
		if !validMemberName(name) || !validDigest(member.Digest) ||
			member.Bytes < 0 || member.Bytes > maxObjectBytes || total > math.MaxInt64-member.Bytes {
			return fmt.Errorf("%w: invalid member name, digest or size", ErrInvalid)
		}
		total += member.Bytes
		for end := strings.LastIndexByte(name, '/'); end >= 0; end = strings.LastIndexByte(name[:end], '/') {
			if _, exists := m.Members[name[:end]]; exists {
				return fmt.Errorf("%w: file is also a parent directory", ErrInvalid)
			}
		}
	}
	return nil
}

func decodeManifest(raw []byte, expected Ref) (Manifest, error) {
	var manifest Manifest
	if digest(raw) != expected.ClosureDigest {
		return manifest, fmt.Errorf("%w: manifest", ErrDigest)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, errors.Join(ErrInvalid, err)
	}
	canonical, err := manifest.encode()
	if err != nil {
		return manifest, err
	}
	if !bytes.Equal(raw, canonical) {
		return manifest, fmt.Errorf("%w: noncanonical manifest", ErrInvalid)
	}
	if manifest.BundleDigest != expected.BundleDigest || manifest.ReaderID != expected.ReaderID {
		return manifest, ErrIncompatible
	}
	if !slices.Equal(manifest.DiskGenerations, expected.DiskGenerations) {
		return manifest, fmt.Errorf("%w: disk generations differ from pinned reference", ErrConflict)
	}
	return manifest, nil
}

func validMemberName(name string) bool {
	if len(name) >= 1024 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || !memberPattern.MatchString(part) {
			return false
		}
	}
	return true
}

func validReader(reader string) bool {
	return reader != "" && len(reader) <= 512 && strings.TrimSpace(reader) == reader &&
		!strings.ContainsAny(reader, "\x00\r\n")
}

func validID(value string) bool {
	return idPattern.MatchString(value)
}

func validDigest(value string) bool {
	return digestPattern.MatchString(value) && value != "sha256:"+strings.Repeat("0", 64)
}

func digest(raw []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

func manifestKey(digest string) string {
	return "closure/v1/manifests/" + strings.TrimPrefix(digest, "sha256:") + ".json"
}

func objectKey(digest string) string {
	return "closure/v1/objects/sha256/" + strings.TrimPrefix(digest, "sha256:")
}

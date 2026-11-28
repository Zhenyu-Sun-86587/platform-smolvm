package deployobserve

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const manifestName = "runtime-bundle.json"

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var readerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+/-]{0,511}$`)

func validReader(reader string) bool { return readerPattern.MatchString(reader) }

func validReaderIfSet(reader string) bool { return reader == "" || validReader(reader) }

func validDigest(digest string) bool { return digestPattern.MatchString(digest) }

type bundleInput struct {
	Digest    string `json:"bundle_digest"`
	Contracts struct {
		ReaderID string `json:"state_reader_id"`
	} `json:"contracts"`
	HostRequirements struct {
		RequiredKVM []string `json:"required_kvm_caps"`
	} `json:"host_requirements"`
	Artifacts []artifactPin `json:"artifacts"`
}

type artifactPin struct {
	Path   string `json:"path"`
	Digest string `json:"sha256"`
	Size   int64  `json:"size"`
}

func observeBundle(ctx context.Context, path string, pin *BundlePin, installed bool) Bundle {
	out := Bundle{Path: path}
	raw, err := readMetadata(path)
	if err != nil {
		out.Evidence = absent(err)
		return out
	}
	var input bundleInput
	if json.Unmarshal(raw, &input) != nil || !validDigest(input.Digest) || !validReader(input.Contracts.ReaderID) {
		out.Evidence = Evidence{Mismatch, "RuntimeBundle manifest has an invalid digest or reader"}
		return out
	}
	out.Digest, out.ReaderID = input.Digest, input.Contracts.ReaderID
	if pin != nil && (pin.Digest != out.Digest || pin.ReaderID != out.ReaderID) {
		out.Evidence = Evidence{Mismatch, "RuntimeBundle does not match the pinned digest and reader"}
		return out
	}
	if err := verifyRuntimeManifest(raw, out.Digest, out.ReaderID); err != nil {
		out.Evidence = Evidence{Mismatch, "RuntimeBundle manifest failed exact digest verification"}
		return out
	}
	out.Evidence = verifyArtifacts(ctx, filepath.Dir(path), filepath.Base(path), input.Artifacts, installed)
	if out.State == Present {
		out.requiredKVM = sorted(input.HostRequirements.RequiredKVM)
		for _, artifact := range input.Artifacts {
			if artifact.Path == "lib/libkrun.so" {
				out.blockRangeLibrary = filepath.Join(filepath.Dir(path), artifact.Path)
				break
			}
		}
	}
	return out
}

func verifyArtifacts(ctx context.Context, root, manifest string, artifacts []artifactPin, installed bool) Evidence {
	if len(artifacts) == 0 || len(artifacts) > 2048 {
		return Evidence{Mismatch, "RuntimeBundle artifact index is invalid"}
	}
	if installed {
		info, err := os.Lstat(root)
		if err != nil {
			return absent(err)
		}
		if !info.IsDir() || info.Mode().Perm()&0o222 != 0 {
			return Evidence{Mismatch, "historical RuntimeBundle directory is not a read-only installation"}
		}
		info, err = os.Lstat(filepath.Join(root, manifest))
		if err != nil {
			return absent(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
			return Evidence{Mismatch, "historical RuntimeBundle manifest is not a read-only file"}
		}
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return absent(err)
	}
	index := make(map[string]bool, len(artifacts))
	for _, item := range artifacts {
		if err := ctx.Err(); err != nil {
			return Evidence{Unknown, "RuntimeBundle artifact observation was interrupted"}
		}
		if !filepath.IsLocal(item.Path) || filepath.Clean(item.Path) != item.Path || item.Path == "." ||
			item.Path == manifest || item.Size <= 0 || !validDigest("sha256:"+item.Digest) || index[item.Path] {
			return Evidence{Mismatch, "RuntimeBundle artifact index is invalid"}
		}
		index[item.Path] = true
		if evidence := checkArtifact(realRoot, item, installed); evidence.State != Present {
			return evidence
		}
	}
	if !installed {
		return Evidence{State: Present}
	}
	// Installed Bundles follow the closed bundle layout. Release candidates
	// can have neighboring files, so only the pinned paths are accessed there.
	var invalid bool
	walkErr := filepath.WalkDir(realRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := filepath.Rel(realRoot, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			invalid = info.Mode().Perm()&0o222 != 0
		} else if name != manifest {
			invalid = !index[name] || !entry.Type().IsRegular()
		}
		if invalid {
			return fs.SkipAll
		}
		return nil
	})
	switch {
	case walkErr != nil:
		return Evidence{Unknown, "installed RuntimeBundle layout could not be inspected"}
	case invalid:
		return Evidence{Mismatch, "installed RuntimeBundle includes writable directories or unindexed entries"}
	default:
		return Evidence{State: Present}
	}
}

func checkArtifact(root string, item artifactPin, installed bool) Evidence {
	path := filepath.Join(root, item.Path)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return absent(err)
	}
	if resolved != path {
		return Evidence{Mismatch, "RuntimeBundle artifact path contains a symbolic link"}
	}
	file, info, err := openRegular(path)
	if err != nil {
		return absent(err)
	}
	defer file.Close()
	if info.Size() != item.Size || (installed && (info.Mode().Perm()&0o222 != 0 || linkCount(info) != 1)) {
		return Evidence{Mismatch, "RuntimeBundle artifact size or installation permissions differ"}
	}
	digest, err := fileDigest(file)
	if err != nil {
		return absent(err)
	}
	if digest != "sha256:"+item.Digest {
		return Evidence{Mismatch, "RuntimeBundle artifact digest differs"}
	}
	return Evidence{State: Present}
}

func observeHistory(ctx context.Context, root string, security map[string]string) ([]Reader, Evidence) {
	var readers []Reader
	var entries []fs.DirEntry
	state := Evidence{State: Present}
	if root == "" {
		state = Evidence{Unknown, "installed RuntimeBundle history path is unspecified"}
	} else {
		var err error
		entries, err = os.ReadDir(root)
		if err != nil {
			state = absent(err)
		}
	}

	register := func(path, expected string) {
		if ctx.Err() != nil {
			state = Evidence{Unknown, "installed reader inspection was interrupted"}
			return
		}
		reader := Reader{Bundle: observeBundle(ctx, path, nil, true)}
		if reader.State == Present && expected != "" && expected != reader.Digest {
			reader.Evidence = Evidence{Mismatch, "historical directory name differs from the Bundle digest"}
		}
		if reader.Digest == "" {
			reader.Digest = expected
		}
		if reader.State != Present {
			state = Evidence{Unknown, "one or more installed RuntimeBundle readers could not be verified"}
		}
		reader.Security = security[reader.Digest]
		if reader.Security == "" {
			reader.Security = "unknown"
		}
		readers = append(readers, reader)
	}

	if state.State == Present {
		stored := filepath.Join(root, manifestName)
		if _, err := os.Lstat(stored); err == nil {
			register(stored, "")
		} else if !errors.Is(err, fs.ErrNotExist) {
			state = Evidence{Unknown, "installed RuntimeBundle history could not be inspected"}
		}
	}
	for _, entry := range entries {
		if validDigest("sha256:" + entry.Name()) {
			register(filepath.Join(root, entry.Name(), manifestName), "sha256:"+entry.Name())
		}
	}
	// Registry restrictions are authoritative even when this Control does
	// not keep the actual reader files that are installed on its Workers.
	for digest, status := range security {
		if status != "quarantined" && status != "revoked" {
			continue
		}
		if !slices.ContainsFunc(readers, func(r Reader) bool { return r.Digest == digest }) && validDigest(digest) {
			readers = append(readers, Reader{Bundle: Bundle{Digest: digest, Evidence: Evidence{State: Missing}}, Security: status})
		}
	}
	slices.SortFunc(readers, func(a, b Reader) int { return strings.Compare(a.Digest+"\x00"+a.Path, b.Digest+"\x00"+b.Path) })
	return readers, state
}

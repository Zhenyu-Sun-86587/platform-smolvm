// Package deployobserve gathers read-only evidence for managed VM inventory and plans.
package deployobserve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	Present  = "present"
	Missing  = "missing"
	Unknown  = "unknown"
	Mismatch = "mismatch"

	maxMetadata = 16 << 20
)

type Target struct {
	ID         string
	Role       string
	SSHAddress string
	Paths      Paths
	Units      []string
	Artifacts  []Artifact
	Bundle     BundlePin
	Worker     *WorkerProfile
	CatalogWAL bool `json:",omitempty"`
}

type Paths struct {
	Root, Config, Data, UnitDir, Lock, InstallState string
	PlatformDB, WorkerDB, BundleHistory, Backups    string
}

type BundlePin struct {
	Manifest, Digest, ReaderID string
}

type Artifact struct {
	ID, Path string
}

type WorkerProfile struct {
	KernelProfile, KernelRelease, KernelABI, Clocksource string
	CPUFlags                                             []string
	Disk                                                 *Disk
	NetworkNamespace, OverlayConfig                      string
	OverlayDomains                                       []string
	SavedFilesUnit                                       string         `json:",omitempty"`
	BucketStorage                                        *BucketStorage `json:",omitempty"`
}
type BucketStorage struct {
	BrokerSocket, CacheDir string
}

type Disk struct {
	Path, Identity string
	MinimumBytes   uint64
}

type Evidence struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type Observation struct {
	TargetFingerprint     string       `json:"target_fingerprint"`
	Install               Install      `json:"install"`
	Lock                  Lock         `json:"lock"`
	Paths                 []Path       `json:"paths,omitempty"`
	Units                 []Unit       `json:"units,omitempty"`
	PlatformSchema        *Schema      `json:"platform_schema,omitempty"`
	WorkerSchema          *Schema      `json:"worker_schema,omitempty"`
	Bundle                Bundle       `json:"bundle"`
	ReaderHistory         Evidence     `json:"reader_history"`
	ReaderReferencesState Evidence     `json:"reader_references_state"`
	Readers               []Reader     `json:"readers,omitempty"`
	ReaderReferences      []Reference  `json:"reader_references,omitempty"`
	Capabilities          []Capability `json:"capabilities,omitempty"`
	WorkerActivity        string       `json:"worker_activity,omitempty"`
	WorkerBroker          string       `json:"worker_broker,omitempty"`
}

type Install struct {
	Evidence
	Revision      string `json:"revision,omitempty"`
	Release       string `json:"release,omitempty"`
	ReleaseDigest string `json:"release_digest,omitempty"`
	ConfigDigest  string `json:"config_digest,omitempty"`
	BundleDigest  string `json:"bundle_digest,omitempty"`
	ReaderID      string `json:"reader_id,omitempty"`
}

type Lock struct {
	Evidence
	Path string `json:"path,omitempty"`
	Held bool   `json:"held"`
}

type Path struct {
	Evidence
	ID     string `json:"id,omitempty"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Digest string `json:"digest,omitempty"`
}

type Unit struct {
	Evidence
	Name     string `json:"name"`
	Activity string `json:"activity"`
	Digest   string `json:"digest,omitempty"`
}

type Schema struct {
	Evidence
	Version int `json:"version,omitempty"`
}

type Bundle struct {
	Evidence
	requiredKVM       []string
	blockRangeLibrary string
	Path              string `json:"path,omitempty"`
	Digest            string `json:"digest,omitempty"`
	ReaderID          string `json:"reader_id,omitempty"`
}

type Reader struct {
	Bundle
	Security string `json:"security,omitempty"`
}

type Reference struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	BundleDigest string `json:"bundle_digest"`
	ReaderID     string `json:"reader_id,omitempty"`
	TargetID     string `json:"target_id,omitempty"`
}

type Capability struct {
	Evidence
	ID     string `json:"id"`
	Domain string `json:"domain,omitempty"`
	Value  string `json:"value,omitempty"`
}

// Fixture is a set of recorded observations keyed by the named operator target.
type Fixture struct {
	Format  int                    `json:"format"`
	Targets map[string]Observation `json:"targets"`
}

func OpenFixture(path string) (*Fixture, error) {
	raw, err := readMetadata(path)
	if err != nil {
		return nil, fmt.Errorf("read observations: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var fixture Fixture
	if err := dec.Decode(&fixture); err != nil {
		return nil, errors.New("invalid observations JSON fields, values or syntax")
	}
	if err := dec.Decode(new(any)); err != io.EOF || fixture.Format != 1 || len(fixture.Targets) == 0 {
		return nil, errors.New("observations must contain one version 1 target map")
	}
	return &fixture, nil
}

func (f *Fixture) Observe(ctx context.Context, target Target) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	observation, ok := f.Targets[target.ID]
	if !ok {
		return Observation{}, fmt.Errorf("no recorded observation for target %q", target.ID)
	}
	if observation.TargetFingerprint != Fingerprint(target) {
		return Observation{}, fmt.Errorf("recorded observation selection differs for target %q", target.ID)
	}
	return observation, nil
}

// Fingerprint binds recorded evidence to the paths and probes it was collected for.
func Fingerprint(target Target) string {
	target.Units = sorted(target.Units)
	target.Artifacts = slices.Clone(target.Artifacts)
	slices.SortFunc(target.Artifacts, func(a, b Artifact) int { return strings.Compare(a.ID, b.ID) })
	if target.Worker != nil {
		worker := *target.Worker
		worker.CPUFlags = sorted(worker.CPUFlags)
		worker.OverlayDomains = sorted(worker.OverlayDomains)
		target.Worker = &worker
	}
	raw, _ := json.Marshal(target)
	return digestBytes(raw)
}

func sorted(values []string) []string {
	values = slices.Clone(values)
	slices.Sort(values)
	return slices.Compact(values)
}

func digestBytes(raw []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

func absent(err error) Evidence {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Evidence{State: Missing, Detail: "path does not exist"}
	case errors.Is(err, fs.ErrPermission):
		return Evidence{State: Unknown, Detail: "permission denied"}
	default:
		return Evidence{State: Unknown, Detail: "cannot inspect path"}
	}
}

func readMetadata(path string) ([]byte, error) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxMetadata {
		return nil, errors.New("metadata too large")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMetadata+1))
	if len(raw) > maxMetadata {
		return nil, errors.New("metadata too large")
	}
	return raw, err
}

func fileDigest(file *os.File) (string, error) {
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", digest.Sum(nil)), nil
}

func openRegular(path string) (*os.File, os.FileInfo, error) {
	// Check the type before opening a path to avoid opening devices and pipes.
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("path is not a regular file")
	}
	f, err := openRead(path)
	if err != nil {
		return nil, nil, err
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() {
		f.Close()
		return nil, nil, errors.New("file changed during observation")
	}
	return f, current, nil
}

func observePath(kind, path string, directory bool) Path {
	out := Path{Kind: kind, Path: path}
	if directory {
		info, err := os.Stat(path)
		switch {
		case err != nil:
			out.Evidence = absent(err)
		case !info.IsDir():
			out.Evidence = Evidence{Mismatch, "expected a directory"}
		default:
			dir, openErr := openRead(path)
			if openErr != nil {
				out.Evidence = absent(openErr)
			} else {
				defer dir.Close()
				current, statErr := dir.Stat()
				if statErr != nil || !os.SameFile(info, current) {
					out.Evidence = Evidence{Unknown, "directory changed during observation"}
				} else {
					out.Evidence = Evidence{State: Present}
				}
			}
		}
		return out
	}
	f, _, err := openRegular(path)
	if err != nil {
		out.Evidence = absent(err)
		return out
	}
	defer f.Close()
	digest, err := fileDigest(f)
	out.Evidence = Evidence{State: Present}
	if err != nil {
		out.Evidence = absent(err)
	}
	out.Digest = digest
	return out
}

// Observe reads the named VM's local install evidence. The caller selects the VM
// explicitly and provides the paths from validated deployment configuration.
func Observe(ctx context.Context, target Target) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	if runtime.GOOS != "linux" {
		return Observation{}, errors.New("local deployment observation requires Linux")
	}
	if target.Role != "control" && target.Role != "worker" && target.Role != "proxy" {
		return Observation{}, errors.New("invalid target role")
	}
	o := Observation{TargetFingerprint: Fingerprint(target)}
	p := target.Paths
	for _, item := range []struct {
		kind, path string
		directory  bool
	}{
		{"root", p.Root, true}, {"config", p.Config, false}, {"data", p.Data, true},
		{"unit_dir", p.UnitDir, true}, {"bundle_history", p.BundleHistory, true}, {"backups", p.Backups, true},
	} {
		if item.path != "" {
			o.Paths = append(o.Paths, observePath(item.kind, item.path, item.directory))
		}
	}
	artifacts := slices.Clone(target.Artifacts)
	slices.SortFunc(artifacts, func(a, b Artifact) int { return strings.Compare(a.ID, b.ID) })
	for _, artifact := range artifacts {
		path := observePath("artifact", artifact.Path, false)
		path.ID = artifact.ID
		o.Paths = append(o.Paths, path)
	}
	o.Install = observeInstall(p.InstallState, p.Root)
	o.Lock = observeLock(p.Lock)
	for _, name := range sorted(target.Units) {
		o.Units = append(o.Units, observeUnit(ctx, p.UnitDir, name))
	}
	if target.Bundle.Manifest != "" {
		o.Bundle = observeBundle(ctx, target.Bundle.Manifest, &target.Bundle, false)
	}
	arch := Evidence{State: Present}
	if runtime.GOARCH != "amd64" {
		arch = Evidence{Mismatch, "managed VM requires Linux x86-64"}
	}
	o.Capabilities = []Capability{{Evidence: arch, ID: "architecture", Value: runtime.GOOS + "/" + runtime.GOARCH}}
	if target.Role == "worker" && target.Worker != nil {
		if len(target.Worker.OverlayDomains) != 0 && target.Worker.OverlayConfig != "" {
			o.Paths = append(o.Paths, observePath("overlay_config", target.Worker.OverlayConfig, false))
		}
		o.Capabilities = append(o.Capabilities, observeWorker(ctx, target.ID, target.Worker, o.Bundle.requiredKVM)...)
		o.Capabilities = append(o.Capabilities, observeWorkerFeatures(ctx, target.Worker, o.Bundle)...)
		if target.CatalogWAL {
			o.WorkerBroker = observeWorkerBroker(ctx, p.Data, target.Bundle.Digest)
		}
	}
	o.observeReaders(ctx, target)
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	return o, nil
}

func observeInstall(marker, root string) Install {
	var out Install
	if marker == "" {
		out.Evidence = Evidence{Unknown, "installation marker path is unspecified"}
		return out
	}
	raw, err := readMetadata(marker)
	if err != nil {
		out.Evidence = absent(err)
		if out.State == Missing && root != "" {
			if _, currentErr := os.Lstat(filepath.Join(root, "current")); !errors.Is(currentErr, fs.ErrNotExist) {
				out.Evidence = Evidence{Unknown, "installation marker is missing and the current release could not be ruled out"}
			}
		}
		return out
	}
	if len(bytes.TrimSpace(raw)) != 0 {
		var state struct {
			Revision      string `json:"revision"`
			Release       string `json:"release"`
			ReleaseDigest string `json:"release_digest"`
			ConfigDigest  string `json:"config_digest"`
			BundleDigest  string `json:"bundle_digest"`
			ReaderID      string `json:"state_reader_id"`
		}
		if json.Unmarshal(raw, &state) != nil || strings.TrimSpace(state.Revision) == "" ||
			(state.ReleaseDigest != "" && !validDigest(state.ReleaseDigest)) ||
			(state.ConfigDigest != "" && !validDigest(state.ConfigDigest)) ||
			(state.BundleDigest != "" && !validDigest(state.BundleDigest)) ||
			(state.BundleDigest == "") != (state.ReaderID == "") {
			out.Evidence = Evidence{Unknown, "installation marker has an unrecognized revision"}
			return out
		}
		return Install{Evidence: Evidence{State: Present}, Revision: state.Revision, Release: state.Release,
			ReleaseDigest: state.ReleaseDigest, ConfigDigest: state.ConfigDigest, BundleDigest: state.BundleDigest, ReaderID: state.ReaderID}
	}
	// The legacy installer writes an empty .installed marker and atomically
	// selects the release through current. Its version is the exposed revision.
	var release struct {
		Version string `json:"version"`
	}
	current := filepath.Join(root, "current", "release-manifest.json")
	raw, err = readMetadata(current)
	if err != nil || json.Unmarshal(raw, &release) != nil || release.Version == "" {
		out.Evidence = Evidence{Unknown, "installation marker exists but the current release revision is unavailable"}
		return out
	}
	return Install{Evidence: Evidence{State: Present}, Revision: release.Version, Release: release.Version}
}

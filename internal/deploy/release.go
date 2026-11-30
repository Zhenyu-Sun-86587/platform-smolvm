package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sandbox-platform/internal/runtime/customsmolvm"
)

const managedReleaseFormat = 2
const releaseManifestName = "release-manifest.json"
const runtimeManifestPath = "runtime/runtime-bundle.json"
const workerVMSlice = "smolvmdeep.slice"

type ReleasePin struct {
	Path   string `yaml:"path" json:"path"`
	Digest string `yaml:"digest" json:"digest"`
}

type ReleaseManifest struct {
	Format         int               `json:"format"`
	Version        string            `json:"version"`
	PlatformSchema int               `json:"schema_version"`
	WorkerSchema   int               `json:"worker_schema_version"`
	RuntimeVersion string            `json:"runtime_version"`
	Architecture   string            `json:"architecture"`
	SourceCommits  ReleaseCommits    `json:"source_commits"`
	RuntimeBundle  ReleaseBundle     `json:"runtime_bundle"`
	Files          []ReleaseFile     `json:"files"`
	Roles          map[Role][]string `json:"roles"`
}

type ReleaseCommits struct {
	Platform            string `json:"platform"`
	Runtime             string `json:"runtime"`
	Libkrun             string `json:"libkrun"`
	LibkrunFW           string `json:"libkrunfw"`
	WorkerKernelArchive string `json:"worker_kernel_archive"`
}

type ReleaseBundle struct {
	Manifest string `json:"manifest"`
	Digest   string `json:"digest"`
	ReaderID string `json:"state_reader_id"`
}

type ReleaseFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

var (
	releaseVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([.-][a-zA-Z0-9]+)*$`)
	releaseCommitPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	releasePathPattern    = regexp.MustCompile(`^[A-Za-z0-9@._+/-]+$`)
)

var releaseRoleUnits = map[Role][]string{
	Control: {"sandbox-control@.service"},
	Worker:  {"sandbox-worker@.service", "sandbox-worker-serve@.service", "sandbox-node-managed@.service"},
	Proxy:   {"sandbox-proxy@.service"},
}

// VerifyRelease checks the pinned format 2 manifest, all indexed files, role
// membership and the exact RuntimeBundle provenance.
func VerifyRelease(filename, digest string) (ReleaseManifest, error) {
	return verifyRelease(context.Background(), filename, digest)
}

func verifyRelease(ctx context.Context, filename, digest string) (ReleaseManifest, error) {
	if !validPath(filename) || !digestPattern.MatchString(digest) || filepath.Base(filename) != releaseManifestName {
		return ReleaseManifest{}, errors.New("expected an absolute release-manifest.json path and SHA-256 pin")
	}
	root := filepath.Dir(filename)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ReleaseManifest{}, err
	}
	raw, err := readReleaseJSON(realRoot, releaseManifestName)
	if err != nil {
		return ReleaseManifest{}, err
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != digest {
		return ReleaseManifest{}, errors.New("release manifest digest differs from the configured pin")
	}
	var manifest ReleaseManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&manifest) != nil || decoder.Decode(new(any)) != io.EOF ||
		manifest.Format != managedReleaseFormat || manifest.Architecture != "amd64" ||
		!releaseVersionPattern.MatchString(manifest.Version) || !releaseVersionPattern.MatchString(manifest.RuntimeVersion) ||
		manifest.PlatformSchema < 1 || manifest.WorkerSchema < 1 {
		return ReleaseManifest{}, errors.New("invalid managed release manifest format, version, architecture or schema")
	}
	source := manifest.SourceCommits
	for _, commit := range []string{source.Platform, source.Runtime, source.Libkrun, source.LibkrunFW, source.WorkerKernelArchive} {
		if !releaseCommitPattern.MatchString(commit) || strings.Trim(commit, "0") == "" {
			return ReleaseManifest{}, errors.New("managed release requires five exact source commits")
		}
	}
	if manifest.RuntimeBundle.Manifest != runtimeManifestPath ||
		!digestPattern.MatchString(manifest.RuntimeBundle.Digest) || !readerPattern.MatchString(manifest.RuntimeBundle.ReaderID) {
		return ReleaseManifest{}, errors.New("invalid managed RuntimeBundle manifest path, digest or reader")
	}
	index, err := manifest.fileIndex()
	if err != nil {
		return ReleaseManifest{}, err
	}
	if err := manifest.verifyRoles(index); err != nil {
		return ReleaseManifest{}, err
	}
	if err := manifest.verifyBundle(realRoot, index); err != nil {
		return ReleaseManifest{}, err
	}
	for _, file := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return ReleaseManifest{}, err
		}
		if err := verifyReleaseFile(realRoot, file); err != nil {
			return ReleaseManifest{}, err
		}
	}
	return manifest, nil
}

func (m ReleaseManifest) fileIndex() (map[string]string, error) {
	if len(m.Files) == 0 || len(m.Files) > 65000 {
		return nil, errors.New("managed release file index is out of bounds")
	}
	files := make(map[string]string, len(m.Files))
	for _, file := range m.Files {
		if !filepath.IsLocal(file.Path) || path.Clean(file.Path) != file.Path || !releasePathPattern.MatchString(file.Path) ||
			file.Path == "." || file.Path == releaseManifestName || !digestPattern.MatchString("sha256:"+file.SHA256) || files[file.Path] != "" {
			return nil, errors.New("managed release file index contains an invalid or repeated entry")
		}
		files[file.Path] = file.SHA256
	}
	if files["install.sh"] == "" {
		return nil, errors.New("managed release installer is absent")
	}
	return files, nil
}

func (m ReleaseManifest) verifyRoles(files map[string]string) error {
	if len(m.Roles) != len(releaseRoleUnits) {
		return errors.New("managed release must contain Control, Worker and Proxy role files")
	}
	for role, units := range releaseRoleUnits {
		members := m.Roles[role]
		seen := make(map[string]bool, len(members))
		for _, name := range members {
			if files[name] == "" || seen[name] || name == "install.sh" {
				return fmt.Errorf("managed release %s role contains an unindexed or repeated file", role)
			}
			seen[name] = true
		}
		required := []string{"bin/sandboxctl"}
		switch role {
		case Control:
			required = append(required, "bin/platformd", "composio/bin/node", "composio/worker.mjs", "composio/connections.mjs",
				"composio/catalogue.mjs", "composio/package.json", "composio/package-lock.json", "composio/node_modules/@composio/core/package.json")
		case Worker:
			required = append(required, "bin/sandbox-node", runtimeManifestPath, "runtime/guest/agent", "runtime/guest/system-debian.tar.gz",
				"guest/bin/sandboxctl", "guest/bin/sandbox-git-credential", "guest/bin/sandbox-agent-session", "guest/bin/taskd",
				"guest/bin/taskctl", "guest/bin/task-runner", "guest/packages/automation.tgz", "guest/packages/client.tgz")
			if slice := ReleaseUnitPath(workerVMSlice); files[slice] != "" {
				required = append(required, slice)
			}
		}
		for _, unit := range units {
			required = append(required, path.Join("systemd", unit))
		}
		for _, member := range required {
			if !seen[member] {
				return fmt.Errorf("managed release %s role is missing %s", role, member)
			}
		}
	}
	return nil
}

func (m ReleaseManifest) verifyBundle(root string, index map[string]string) error {
	raw, err := readReleaseJSON(root, m.RuntimeBundle.Manifest)
	if err != nil {
		return err
	}
	route := customsmolvm.Route{Bundle: m.RuntimeBundle.Digest, Reader: m.RuntimeBundle.ReaderID}
	if err := route.VerifyManifest(raw); err != nil {
		return err
	}
	var bundle struct {
		Sources map[string]struct {
			Commit string `json:"commit"`
		} `json:"sources"`
		Artifacts []ReleaseFile `json:"artifacts"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return err
	}
	if bundle.Sources["smolvm"].Commit != m.SourceCommits.Runtime || bundle.Sources["libkrun"].Commit != m.SourceCommits.Libkrun ||
		bundle.Sources["libkrunfw"].Commit != m.SourceCommits.LibkrunFW {
		return errors.New("RuntimeBundle source commits differ from the release")
	}
	worker := make(map[string]bool, len(m.Roles[Worker]))
	for _, name := range m.Roles[Worker] {
		worker[name] = true
	}
	bundlePaths := map[string]bool{runtimeManifestPath: true}
	for _, file := range bundle.Artifacts {
		name := "runtime/" + file.Path
		if bundlePaths[name] || !worker[name] || index[name] == "" || index[name] != file.SHA256 {
			return errors.New("RuntimeBundle artifact index differs from the Worker release role")
		}
		bundlePaths[name] = true
	}
	for name := range index {
		if strings.HasPrefix(name, "runtime/") && !bundlePaths[name] {
			return errors.New("release has unindexed RuntimeBundle files")
		}
	}
	const evidencePath = "runtime/metadata/managed-acceptance.json"
	evidence, err := readReleaseJSON(root, evidencePath)
	var measured struct {
		PlatformdSHA256 string `json:"platformd_sha256"`
	}
	if err != nil || json.Unmarshal(evidence, &measured) != nil || !bundlePaths[evidencePath] ||
		measured.PlatformdSHA256 != "sha256:"+index["bin/platformd"] {
		return errors.New("managed RuntimeBundle evidence differs from the release platformd")
	}
	return nil
}

func openReleaseFile(root, name string) (*os.File, error) {
	filename := filepath.Join(root, name)
	resolved, err := filepath.EvalSymlinks(filename)
	if err != nil {
		return nil, fmt.Errorf("release file %s is unavailable", name)
	}
	before, err := os.Lstat(filename)
	if err != nil || resolved != filename || !before.Mode().IsRegular() {
		return nil, fmt.Errorf("release file %s is not a regular file at its indexed path", name)
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("cannot open release file %s", name)
	}
	current, err := file.Stat()
	if err != nil || !os.SameFile(before, current) {
		file.Close()
		return nil, fmt.Errorf("release file %s changed during inspection", name)
	}
	return file, nil
}

func readReleaseJSON(root, name string) ([]byte, error) {
	file, err := openReleaseFile(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const max = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(file, max+1))
	if len(raw) > max {
		return nil, fmt.Errorf("release metadata %s exceeds 16 MiB", name)
	}
	return raw, err
}

func verifyReleaseFile(root string, member ReleaseFile) error {
	file, err := openReleaseFile(root, member.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != member.SHA256 {
		return fmt.Errorf("release file %s digest differs", member.Path)
	}
	return nil
}

// ArtifactPath resolves a target artifact to its corresponding indexed role
// file. An exact install-relative path wins over an otherwise unique digest.
func (m ReleaseManifest) ArtifactPath(target Target, artifact Artifact) (string, bool) {
	relative := strings.TrimPrefix(artifact.Path, target.Paths.Root+"/")
	relative = strings.TrimPrefix(relative, "current/")
	var exact, match string
	count := 0
	for _, file := range m.Files {
		if "sha256:"+file.SHA256 != artifact.Digest || !slices.Contains(m.Roles[target.Role], file.Path) || strings.HasPrefix(file.Path, "systemd/") {
			continue
		}
		if file.Path == relative {
			exact = file.Path
		}
		match = file.Path
		count++
	}
	if exact != "" {
		return exact, true
	}
	return match, count == 1
}

// ReleaseUnitPath finds the role template for a concrete systemd instance.
func ReleaseUnitPath(unit string) string {
	prefix, instance, templated := strings.Cut(unit, "@")
	if templated {
		unit = prefix + "@" + path.Ext(instance)
	}
	return path.Join("systemd", unit)
}

func roleUnitName(template, root string) string {
	var instance strings.Builder
	for i, c := range []byte(strings.TrimPrefix(path.Join(root, ".deploy-role.env"), "/")) {
		switch {
		case c == '/':
			instance.WriteByte('-')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == ':', c == '.' && i > 0:
			instance.WriteByte(c)
		default:
			fmt.Fprintf(&instance, `\x%02x`, c)
		}
	}
	prefix, suffix, _ := strings.Cut(template, "@")
	return prefix + "@" + instance.String() + suffix
}

func installedReleaseMatches(o InstallObservation, target Target, version, digest string) bool {
	if o.Release != version || o.ReleaseDigest != digest || o.ConfigDigest != target.ConfigDigest {
		return false
	}
	if target.Bundle != nil {
		return o.BundleDigest == target.Bundle.Digest && o.ReaderID == target.Bundle.ReaderID
	}
	return o.BundleDigest == "" && o.ReaderID == ""
}

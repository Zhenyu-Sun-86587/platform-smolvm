package deployops

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"sandbox-platform/internal/runtime/customsmolvm"
)

const manifestLimit = 64 << 10
const monolithMarker = ".verified-monolith"
const composioArchive = "composio.tar.gz"
const rootfsArchive = "guest/system-debian.tar.gz"

var errManifestAbsent = errors.New("release has no layered manifest")

type releaseManifest struct {
	Schema string                  `json:"schema"`
	Tag    string                  `json:"tag"`
	Arch   string                  `json:"arch"`
	Layers map[string]releaseLayer `json:"layers"`
}

type releaseLayer struct {
	Asset      string            `json:"asset"`
	ReleaseTag string            `json:"release_tag"`
	SHA256     string            `json:"sha256"`
	Size       int64             `json:"size"`
	Files      map[string]string `json:"files"`
}

// The manifest cannot add paths to an archive or redirect installed-file reuse.
// Older platform builds can omit the CLI and optional Guest binaries.
var layerPaths = map[string][]string{
	"platform":     {"platformd", "sandbox-node", "deepfork-deploy", "setup.sh", "release-tag", "sandboxctl", "sandbox-taskd", "sandbox-agent-session", composioArchive, customsmolvm.SelfHostQualificationFile},
	"worker":       {"runtime/smolvm-resourced"},
	"vmm-firmware": {"runtime/smolvm", "libkrun.so", "firmware/libkrunfw.so", "firmware/vmlinux", "firmware/kernel.config", "guest/identity-helper"},
	"rootfs":       {rootfsArchive},
}

func optionalPlatformArtifact(path string) bool {
	return path == "sandboxctl" || path == "sandbox-taskd" || path == "sandbox-agent-session" || path == customsmolvm.SelfHostQualificationFile
}

var installedPaths = map[string]string{
	"runtime/smolvm-resourced": "runtime/smolvm-resourced",
	"runtime/smolvm":           "runtime/smolvm-bin",
	"libkrun.so":               "runtime/lib/libkrun.so",
	"firmware/libkrunfw.so":    "runtime/lib/libkrunfw.so",
	"firmware/vmlinux":         "runtime/guest/vmlinux",
	"firmware/kernel.config":   "runtime/guest/kernel.config",
	"guest/identity-helper":    "runtime/guest/identity-helper",
}

func (e *engine) requiredLayers() []string {
	names := []string{"platform"}
	cmd := e.o.Command
	if HasWorker(cmd) || cmd == "upgrade" && HasWorker(e.h.Role) {
		names = append(names, "worker", "vmm-firmware")
		if e.o.SystemImage == "" && !e.skipRootfs {
			names = append(names, "rootfs")
		}
	}
	return names
}

func validDigest(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && len(s) == sha256.Size*2
}

func parseManifest(path, tag string) (*releaseManifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m releaseManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("release manifest: %w", err)
	}
	if m.Schema != "SelfHostReleaseManifest/1" || m.Arch != "linux-amd64" || m.Tag != tag || len(m.Layers) != len(layerPaths) {
		return nil, errors.New("incompatible release manifest")
	}
	for name, paths := range layerPaths {
		l := m.Layers[name]
		if !identifier.MatchString(l.ReleaseTag) || !identifier.MatchString(l.Asset) || strings.Contains(l.Asset, "..") ||
			!validDigest(l.SHA256) || l.Size <= 0 {
			return nil, fmt.Errorf("invalid %s layer reference", name)
		}
		count := 0
		for _, p := range paths {
			d, ok := l.Files[p]
			if !ok && optionalPlatformArtifact(p) {
				continue
			}
			if !validDigest(d) {
				return nil, fmt.Errorf("missing or invalid %s digest for %s", name, p)
			}
			l.Files[p] = strings.ToLower(d)
			count++
		}
		if len(l.Files) != count {
			return nil, fmt.Errorf("unexpected file in %s layer", name)
		}
		l.SHA256 = strings.ToLower(l.SHA256)
		m.Layers[name] = l
	}
	return &m, nil
}

func (e *engine) trusted(info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Uid == e.cacheUID && info.Mode().Perm()&0022 == 0
}

func (e *engine) cacheDir(path string) error {
	err := os.Mkdir(path, 0755)
	if err == nil {
		return os.Chmod(path, 0755) // setup.sh can run with umask 077
	}
	if !os.IsExist(err) {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || !e.trusted(fi) {
		return fmt.Errorf("untrusted release cache directory: %s", path)
	}
	return nil
}

func (e *engine) cacheFile(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || !e.trusted(fi) {
		return nil, fmt.Errorf("untrusted release cache file: %s", path)
	}
	return fi, nil
}

func (e *engine) checkReleaseTree(dest string) error {
	return filepath.Walk(dest, func(p string, fi os.FileInfo, err error) error {
		if p == dest && os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !(fi.IsDir() || p != dest && fi.Mode().IsRegular()) || !e.trusted(fi) {
			return fmt.Errorf("untrusted cached release entry: %s", p)
		}
		return nil
	})
}

func (e *engine) releaseArtifacts() error {
	root := e.cacheRoot
	if root == "" {
		root = "/var/tmp/deepfork-selfhost-release"
	}
	// Validate each component below the shared /var/tmp parent before using it.
	parts := []string{""}
	if e.o.Repo != DefaultRepo {
		parts = append(parts, strings.Split(e.o.Repo, "/")...)
	}
	base := root
	for _, part := range append(parts, e.o.Tag) {
		base = filepath.Join(base, part)
		if err := e.cacheDir(base); err != nil {
			return err
		}
	}
	dest := filepath.Join(base, "build-artifacts")
	if err := e.checkReleaseTree(dest); err != nil {
		return err
	}

	work, err := os.MkdirTemp(base, ".fetch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	m, err := e.loadManifest(base, work, dest)
	if errors.Is(err, errManifestAbsent) {
		if err := e.fetchRelease(dest); err != nil {
			return err
		}
		return e.selectSystemImage()
	}
	if err != nil {
		return err
	}
	if m == nil {
		e.art = dest
		return e.selectSystemImage()
	}
	e.rootfsStamp = m.Layers["rootfs"].Files[rootfsArchive]
	if err := e.selectSystemImage(); err != nil {
		return err
	}

	cache := filepath.Join(root, ".layers")
	if err := e.cacheDir(cache); err != nil {
		return err
	}
	if err := e.cacheDir(dest); err != nil {
		return err
	}
	for _, name := range e.requiredLayers() {
		if err := e.materializeLayer(name, m.Layers[name], dest, cache, work); err != nil {
			return fmt.Errorf("layer %s: %w", name, err)
		}
	}
	if _, listed := m.Layers["platform"].Files[customsmolvm.SelfHostQualificationFile]; !listed {
		if err := os.Remove(filepath.Join(dest, customsmolvm.SelfHostQualificationFile)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	e.art = dest
	return nil
}

// A nil manifest denotes a cached legacy monolith. Pre-layered clients only published
// complete directories. Layered clients commit the manifest before creating dest.
func (e *engine) loadManifest(base, work, dest string) (*releaseManifest, error) {
	name := "deepfork-smolvm-" + e.o.Tag + "-linux-amd64-manifest.json"
	path := filepath.Join(base, name)
	fi, err := e.cacheFile(path)
	if err == nil {
		if fi.Size() > manifestLimit {
			return nil, errors.New("cached release manifest too large")
		}
		return parseManifest(path, e.o.Tag)
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if completeMonolith(dest) {
		return nil, nil
	}
	url := e.releasesURL() + "/download/" + e.o.Tag
	if err := e.fetchVerified(url, work, name, manifestLimit); err != nil {
		var s *downloadStatus
		if errors.As(err, &s) && s.code == http.StatusNotFound && s.url == url+"/"+name {
			return nil, errManifestAbsent
		}
		return nil, err
	}
	tmp := filepath.Join(work, name)
	m, err := parseManifest(tmp, e.o.Tag)
	if err != nil {
		return nil, err
	}
	return m, os.Rename(tmp, path)
}

// An older, fully extracted monolith can be used offline. A single binary is
// ambiguous if cache maintenance removed the manifest of a partial release.
func completeMonolith(dest string) bool {
	if fi, err := os.Lstat(filepath.Join(dest, monolithMarker)); err == nil && fi.Mode().IsRegular() {
		fi, err := os.Lstat(filepath.Join(dest, "platformd"))
		return err == nil && fi.Mode().IsRegular()
	}
	for _, paths := range layerPaths {
		for _, p := range paths {
			if optionalPlatformArtifact(p) {
				continue
			}
			fi, err := os.Lstat(filepath.Join(dest, p))
			if err != nil || !fi.Mode().IsRegular() {
				return false
			}
		}
	}
	return true
}

// Plan.Execute holds the host deployment lock. Verify files individually so an
// interrupted publish or a previous role's smaller selection can be completed.
func (e *engine) materializeLayer(name string, l releaseLayer, dest, cache, work string) error {
	size := fmt.Sprintf("%.1f MiB", float64(l.Size)/(1<<20))
	present, err := e.layerPresent(dest, l)
	if err != nil {
		return err
	}
	if present {
		e.phase(fmt.Sprintf("Reusing extracted %s (%s)", name, size), fmt.Sprintf("已复用解压的 %s（%s）", name, size))
		return nil
	}

	stage, err := os.MkdirTemp(work, ".layer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := e.stageLayer(name, size, l, stage, filepath.Join(cache, l.SHA256+".tar.gz")); err != nil {
		return err
	}
	for p := range l.Files {
		dst := filepath.Join(dest, p)
		if err := e.cacheDir(filepath.Dir(dst)); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(stage, p), dst); err != nil {
			return err
		}
	}
	return nil
}

func (e *engine) layerPresent(dest string, l releaseLayer) (bool, error) {
	for p, want := range l.Files {
		err := e.verifyDigest(filepath.Join(dest, p), want)
		if os.IsNotExist(err) || errors.Is(err, errDigestMismatch) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func (e *engine) stageLayer(name, size string, l releaseLayer, stage, archive string) error {
	extract := func(src string) error {
		phase := T(e.o.Lang, "Extracting "+name+"…", "正在解压 "+name+"…")
		return e.readWithProgress(src, phase, func(r io.Reader) error { return extractLayer(r, l, stage) })
	}

	fi, err := e.cacheFile(archive)
	switch {
	case err == nil:
		if fi.Size() == l.Size {
			err := e.verifyDigest(archive, l.SHA256)
			if err == nil {
				e.phase(fmt.Sprintf("Reusing cached %s (%s)", name, size), fmt.Sprintf("已命中缓存，跳过下载 %s（%s）", name, size))
				return extract(archive)
			}
			if !errors.Is(err, errDigestMismatch) {
				return err
			}
		}
		if err := os.Remove(archive); err != nil {
			return err
		}
	case os.IsNotExist(err):
		if name == "worker" || name == "vmm-firmware" {
			seeded, err := e.seedInstalled(l, stage)
			if err != nil {
				return err
			}
			if seeded {
				e.phase(fmt.Sprintf("Reusing installed %s (%s)", name, size), fmt.Sprintf("已复用本机运行时的 %s（%s）", name, size))
				return nil
			}
		}
	default:
		return err
	}

	tmp := filepath.Join(stage, ".archive")
	url := e.releasesURL() + "/download/" + l.ReleaseTag + "/" + l.Asset
	label := T(e.o.Lang, fmt.Sprintf("Downloading %s (%s)…", name, size), fmt.Sprintf("正在下载 %s（%s）…", name, size))
	if err := e.downloadLabeled(url, tmp, label, l.Size); err != nil {
		return err
	}
	fi, err = os.Stat(tmp)
	if err != nil {
		return err
	}
	if fi.Size() != l.Size {
		return fmt.Errorf("expected %d bytes, got %d", l.Size, fi.Size())
	}
	if err := e.verifyDigest(tmp, l.SHA256); err != nil {
		return err
	}
	if err := extract(tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, archive)
}

func (e *engine) seedInstalled(l releaseLayer, stage string) (bool, error) {
	for p, want := range l.Files {
		src := filepath.Join(e.o.Install, installedPaths[p])
		fi, err := os.Lstat(src)
		if os.IsNotExist(err) || err == nil && !fi.Mode().IsRegular() {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		err = e.readWithProgress(src, T(e.o.Lang, "Checking installed "+p, "正在校验本机 "+p), func(r io.Reader) error {
			return stageFile(stage, p, want, r)
		})
		if errors.Is(err, errDigestMismatch) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func stageFile(dir, p, want string, r io.Reader) error {
	dst := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	mode := os.FileMode(0755)
	switch p {
	case "release-tag", "libkrun.so", "firmware/libkrunfw.so", "firmware/vmlinux", "firmware/kernel.config", "guest/system-debian.tar.gz", composioArchive:
		mode = 0644
	}
	h := sha256.New()
	if err := replaceFile(dst, mode, io.TeeReader(r, h)); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("%w for %s", errDigestMismatch, p)
	}
	return nil
}

func extractLayer(r io.Reader, l releaseLayer, stage string) error {
	dirs := map[string]bool{".": true}
	for p := range l.Files {
		dirs[filepath.Dir(p)] = true
	}
	seen := make(map[string]bool)
	err := readReleaseTar(r, func(p string, h *tar.Header, body io.Reader) error {
		if h.Typeflag == tar.TypeDir && dirs[p] {
			return nil
		}
		want, ok := l.Files[p]
		if h.Typeflag != tar.TypeReg || !ok || seen[p] {
			return fmt.Errorf("unexpected archive entry %q", h.Name)
		}
		if err := stageFile(stage, p, want, body); err != nil {
			return err
		}
		seen[p] = true
		return nil
	})
	if err == nil && len(seen) != len(l.Files) {
		return errors.New("incomplete layer archive")
	}
	return err
}

// Both release formats contain only relative directories and regular files.
func readReleaseTar(r io.Reader, visit func(string, *tar.Header, io.Reader) error) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// tar stops at its end marker. Read through gzip's checksum/trailer too.
			_, err = io.Copy(io.Discard, gz)
			return err
		}
		if err != nil {
			return err
		}
		p := strings.TrimPrefix(h.Name, "./")
		switch h.Typeflag {
		case tar.TypeDir:
			p = strings.TrimSuffix(p, "/")
			if h.Name == "./" {
				p = "."
			}
		case tar.TypeReg:
		default:
			return fmt.Errorf("unexpected archive entry %q (type %d)", h.Name, h.Typeflag)
		}
		if !fs.ValidPath(p) {
			return fmt.Errorf("invalid archive path %q", h.Name)
		}
		if err := visit(p, h, tr); err != nil {
			return err
		}
	}
}

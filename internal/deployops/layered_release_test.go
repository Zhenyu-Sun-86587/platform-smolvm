package deployops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"sandbox-platform/internal/runtime/customsmolvm"
)

const releasePrefix = "/" + DefaultRepo + "/releases/download/"

type releaseFixture struct {
	*engine
	t        *testing.T
	web      string
	mu       sync.Mutex
	requests []string
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	f := &releaseFixture{t: t, web: t.TempDir(), engine: &engine{
		ctx: t.Context(), o: Options{Repo: DefaultRepo, Command: All, Install: t.TempDir(), Etc: t.TempDir()},
		cacheRoot: t.TempDir(), cacheUID: uint32(os.Geteuid()),
	}}
	files := http.FileServer(http.Dir(f.web))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f.client = fixtureClient(server)
	return f
}

func putFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0644); err != nil {
		t.Fatal(err)
	}
}

func hashBytes(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

type tarEntry struct {
	path string
	kind byte
	body string
}

func makeTar(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, ent := range entries {
		h := tar.Header{Name: ent.path, Mode: 0755, Size: int64(len(ent.body)), Typeflag: ent.kind}
		if ent.kind == tar.TypeSymlink || ent.kind == tar.TypeLink {
			h.Linkname = "somewhere"
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(ent.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func manifestName(tag string) string { return "deepfork-smolvm-" + tag + "-linux-amd64-manifest.json" }

func (f *releaseFixture) asset(tag, asset string) string {
	return filepath.Join(f.web, releasePrefix, tag, asset)
}

func (f *releaseFixture) sign(tag, name string, b []byte) {
	putFile(f.t, f.asset(tag, name), b)
	record := hashBytes(b) + "  " + name + "\n"
	putFile(f.t, f.asset(tag, name+".sha256"), []byte(record))
}

func (f *releaseFixture) publishManifest(m releaseManifest) {
	f.t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	f.sign(m.Tag, manifestName(m.Tag), b)
}

func (f *releaseFixture) publish(tag string, previous *releaseManifest) releaseManifest {
	f.t.Helper()
	m := releaseManifest{Schema: "SelfHostReleaseManifest/1", Arch: "linux-amd64", Tag: tag, Layers: map[string]releaseLayer{}}
	for name, paths := range layerPaths {
		if previous != nil && name != "platform" {
			m.Layers[name] = previous.Layers[name]
			continue
		}
		l := releaseLayer{ReleaseTag: tag, Files: map[string]string{}}
		var entries []tarEntry
		for _, p := range paths {
			if p == customsmolvm.SelfHostQualificationFile {
				continue
			}
			body := p
			if name == "platform" {
				body += tag
			}
			l.Files[p] = hashBytes([]byte(body))
			entries = append(entries, tarEntry{p, tar.TypeReg, body})
		}
		b := makeTar(f.t, entries...)
		l.Size, l.SHA256 = int64(len(b)), hashBytes(b)
		l.Asset = "deepfork-layer-" + name + "-" + l.SHA256[:12] + "-linux-amd64.tar.gz"
		putFile(f.t, f.asset(tag, l.Asset), b)
		m.Layers[name] = l
	}
	f.publishManifest(m)
	return m
}

func (f *releaseFixture) recordRootfs(m releaseManifest) {
	stamp := m.Layers["rootfs"].Files[rootfsArchive]
	putFile(f.t, filepath.Join(f.o.Etc, "templates.json"), []byte(fmt.Sprintf(`[{"_selfhost_rootfs":%q}]`, stamp)))
}

func (f *releaseFixture) checkRequests(paths ...string) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var want []string
	for _, p := range paths {
		want = append(want, "GET "+releasePrefix+p)
	}
	if !slices.Equal(f.requests, want) {
		f.t.Fatalf("requests\n got %q\nwant %q", f.requests, want)
	}
	f.requests = nil
}

func (f *releaseFixture) checkDownloads(m releaseManifest, manifest bool, layers ...string) {
	f.t.Helper()
	var paths []string
	if manifest {
		p := m.Tag + "/" + manifestName(m.Tag)
		paths = append(paths, p, p+".sha256")
	}
	for _, name := range layers {
		l := m.Layers[name]
		paths = append(paths, l.ReleaseTag+"/"+l.Asset)
	}
	f.checkRequests(paths...)
}

func (f *releaseFixture) fetch(tag, cmd, role string) {
	f.t.Helper()
	f.o.Tag, f.o.Command, f.h.Role = tag, cmd, role
	if err := f.artifacts(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *releaseFixture) verifyFiles(m releaseManifest, layers ...string) {
	f.t.Helper()
	for _, name := range layers {
		for path, want := range m.Layers[name].Files {
			b, err := os.ReadFile(filepath.Join(f.art, path))
			if err != nil || hashBytes(b) != want {
				f.t.Fatalf("bad extracted %s: %v", path, err)
			}
		}
	}
}

func (f *releaseFixture) archive(l releaseLayer) string {
	return filepath.Join(f.cacheRoot, ".layers", l.SHA256+".tar.gz")
}

func TestLayeredIncrementalUpgrade(t *testing.T) {
	f := newReleaseFixture(t)
	first := f.publish("v1", nil)
	second := f.publish("v2", &first)
	all := []string{"platform", "worker", "vmm-firmware", "rootfs"}
	f.fetch("v1", All, "")
	f.checkDownloads(first, true, all...)
	f.verifyFiles(first, all...)
	for _, l := range first.Layers {
		p := f.archive(l)
		info, err := os.Lstat(p)
		if err != nil || info.Mode() != 0644 {
			t.Fatalf("cache file %s: %v, %v", p, info, err)
		}
		if err := f.verifyDigest(p, l.SHA256); err != nil {
			t.Fatal(err)
		}
	}

	var phases []string
	f.progress = func(p Progress) { phases = append(phases, p.Phase) }
	f.fetch("v2", "upgrade", All)
	f.checkDownloads(second, true, "platform")
	f.verifyFiles(second, all...)
	if f.skipRootfs {
		t.Fatal("upgrade trusted a release tag without an applied image receipt")
	}
	for _, name := range []string{"worker", "vmm-firmware"} {
		if !strings.Contains(strings.Join(phases, "\n"), "Reusing cached "+name+" (") {
			t.Fatalf("missing cache status for %s", name)
		}
	}
	f.recordRootfs(second)
	f.fetch("v2", "upgrade", All)
	f.checkRequests()
	if !f.skipRootfs || slices.Contains(f.requiredLayers(), "rootfs") {
		t.Fatal("upgrade selected an already applied rootfs")
	}
	next := f.publish("v3", &second)
	disk := "updated release image"
	body := makeTar(t, tarEntry{rootfsArchive, tar.TypeReg, disk})
	layer := releaseLayer{Asset: "new-rootfs.tar.gz", ReleaseTag: next.Tag, Size: int64(len(body)),
		SHA256: hashBytes(body), Files: map[string]string{rootfsArchive: hashBytes([]byte(disk))}}
	next.Layers["rootfs"] = layer
	putFile(t, f.asset(next.Tag, layer.Asset), body)
	f.publishManifest(next)
	f.fetch("v3", "upgrade", All)
	f.checkDownloads(next, true, "platform", "rootfs")
	f.verifyFiles(next, all...)
	if f.skipRootfs {
		t.Fatal("upgrade skipped a changed rootfs")
	}
}

func TestLayeredInstalledRuntimeAndSameTagInstall(t *testing.T) {
	for _, stale := range []string{"", "runtime/smolvm", "runtime/smolvm-resourced"} {
		t.Run("changed_"+filepath.Base(stale), func(t *testing.T) {
			f := newReleaseFixture(t)
			old := f.publish("v1", nil)
			m := f.publish("v2", &old)
			f.recordRootfs(old)
			for p, installed := range installedPaths {
				body := p
				if p == stale {
					body += "old"
				}
				putFile(t, filepath.Join(f.o.Install, installed), []byte(body))
			}
			var phases []string
			f.o.Lang = "zh"
			f.progress = func(p Progress) { phases = append(phases, p.Phase) }
			f.fetch(m.Tag, "upgrade", Worker)
			got := []string{"platform"}
			if stale == "runtime/smolvm" {
				got = append(got, "vmm-firmware")
			}
			if stale == "runtime/smolvm-resourced" {
				got = append(got, "worker")
			}
			f.checkDownloads(m, true, got...)
			f.verifyFiles(m, "platform", "worker", "vmm-firmware")
			if stale == "" {
				for _, name := range []string{"worker", "vmm-firmware"} {
					if exists(f.archive(m.Layers[name])) || !strings.Contains(strings.Join(phases, "\n"), "已复用本机运行时的 "+name) {
						t.Fatalf("expected installed reuse for %s", name)
					}
				}
			}
			f.fetch(m.Tag, Worker, "")
			f.checkDownloads(m, false, "rootfs")
			f.verifyFiles(m, "rootfs")
			f.fetch(m.Tag, Worker, "")
			f.checkRequests()
		})
	}
}

func TestLayeredRoleSelection(t *testing.T) {
	for _, tc := range []struct {
		cmd, role, image string
		want             []string
	}{
		{Control, "", "", []string{"platform"}},
		{"upgrade", Control, "", []string{"platform"}},
		{All, "", "/custom", []string{"platform", "worker", "vmm-firmware"}},
		{Worker, "", "/custom", []string{"platform", "worker", "vmm-firmware"}},
	} {
		t.Run(tc.cmd+"_"+tc.role, func(t *testing.T) {
			f := newReleaseFixture(t)
			m := f.publish("v1", nil)
			f.o.SystemImage = tc.image
			f.fetch(m.Tag, tc.cmd, tc.role)
			f.checkDownloads(m, true, tc.want...)
			f.verifyFiles(m, tc.want...)
		})
	}
}

func TestLayeredLegacyFallback(t *testing.T) {
	f := newReleaseFixture(t)
	const tag = "legacy"
	asset := "deepfork-smolvm-" + tag + "-linux-amd64.tar.gz"
	var entries []tarEntry
	for _, paths := range layerPaths {
		for _, p := range paths {
			entries = append(entries, tarEntry{"top/" + p, tar.TypeReg, "legacy " + p})
		}
	}
	f.sign(tag, asset, makeTar(t, entries...))
	putFile(t, filepath.Join(f.cacheRoot, tag, "build-artifacts/platformd"), []byte("partial"))
	f.fetch(tag, Control, "")
	f.checkRequests(tag+"/"+manifestName(tag), tag+"/"+asset+".sha256", tag+"/"+asset)
	if read(filepath.Join(f.art, "platformd")) != "legacy platformd" {
		t.Fatal("missing legacy platformd")
	}
	f.fetch(tag, Control, "")
	f.checkRequests()
	// Existing clients extracted the full layout without a verification marker.
	if err := os.Remove(filepath.Join(f.art, monolithMarker)); err != nil {
		t.Fatal(err)
	}
	f.fetch(tag, Worker, "")
	f.checkRequests()
}

func TestLayeredInvalidManifest(t *testing.T) {
	for _, issue := range []string{"checksum", "missing checksum", "JSON", "schema", "architecture", "tag", "missing layer", "missing file", "missing Composio",
		"path traversal", "URL", "control character", "release tag", "foreign file", "bad file digest", "bad archive digest", "zero size"} {
		t.Run(issue, func(t *testing.T) {
			f := newReleaseFixture(t)
			m := f.publish("v1", nil)
			l := m.Layers["rootfs"] // validate even layers that this host will skip
			name := manifestName(m.Tag)
			path := f.asset(m.Tag, name)
			switch issue {
			case "checksum":
				putFile(t, path, []byte("{}"))
			case "missing checksum":
				if err := os.Remove(path + ".sha256"); err != nil {
					t.Fatal(err)
				}
			case "JSON":
				f.sign(m.Tag, name, []byte("{"))
			case "schema":
				m.Schema = "SelfHostReleaseManifest/2"
			case "architecture":
				m.Arch = "linux-arm64"
			case "tag":
				m.Tag = "wrong"
			case "missing layer":
				delete(m.Layers, "worker")
			case "missing file":
				delete(l.Files, "guest/system-debian.tar.gz")
			case "missing Composio":
				delete(m.Layers["platform"].Files, composioArchive)
			case "path traversal":
				l.Asset = "../escape"
			case "URL":
				l.Asset = "https://example.invalid/file"
			case "control character":
				l.Asset = "bad\nfile"
			case "release tag":
				l.ReleaseTag = "../other"
			case "foreign file":
				l.Files["platformd"] = l.SHA256
			case "bad file digest":
				l.Files["guest/system-debian.tar.gz"] = "0"
			case "bad archive digest":
				l.SHA256 = "0"
			case "zero size":
				l.Size = 0
			}
			if issue != "checksum" && issue != "missing checksum" && issue != "JSON" {
				m.Layers["rootfs"] = l
				b, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				f.sign("v1", name, b)
			}
			f.o.Tag, f.o.Command = "v1", Control
			if err := f.artifacts(); err == nil {
				t.Fatal("accepted invalid manifest")
			}
			f.checkRequests("v1/"+name, "v1/"+name+".sha256")
		})
	}
}

func TestLayeredCorruption(t *testing.T) {
	f := newReleaseFixture(t)
	m := f.publish("v1", nil)
	l := m.Layers["platform"]
	p := f.asset(m.Tag, l.Asset)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 1
	putFile(t, p, b)
	f.o.Tag, f.o.Command = m.Tag, Control
	if err := f.artifacts(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatal("expected corrupt download to fail", err)
	}
	f.checkDownloads(m, true, "platform")
	if exists(f.archive(l)) || f.art != "" {
		t.Fatal("published corrupt archive")
	}
	putFile(t, f.archive(l), b)
	b[0] ^= 1
	putFile(t, p, b)
	f.fetch(m.Tag, Control, "")
	f.checkDownloads(m, false, "platform")
	f.verifyFiles(m, "platform")
	if err := f.verifyDigest(f.archive(l), l.SHA256); err != nil {
		t.Fatal(err)
	}
}

func TestLayeredArchiveEntries(t *testing.T) {
	valid := tarEntry{"runtime/smolvm-resourced", tar.TypeReg, "worker"}
	l := releaseLayer{Files: map[string]string{valid.path: hashBytes([]byte(valid.body))}}
	for _, tc := range []struct {
		name    string
		entries []tarEntry
	}{
		{"complete", []tarEntry{{"runtime/", tar.TypeDir, ""}, valid}},
		{"missing", nil},
		{"traversal", []tarEntry{{"../escape", tar.TypeReg, ""}}},
		{"absolute", []tarEntry{{"/runtime/smolvm-resourced", tar.TypeReg, ""}}},
		{"unlisted", []tarEntry{valid, {"platformd", tar.TypeReg, ""}}},
		{"duplicate", []tarEntry{valid, valid}},
		{"symlink", []tarEntry{{valid.path, tar.TypeSymlink, ""}}},
		{"hardlink", []tarEntry{{valid.path, tar.TypeLink, ""}}},
		{"foreign directory", []tarEntry{{"../runtime/", tar.TypeDir, ""}, valid}},
		{"file digest mismatch", []tarEntry{{valid.path, tar.TypeReg, "other"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := extractLayer(bytes.NewReader(makeTar(t, tc.entries...)), l, t.TempDir())
			if (err == nil) != (tc.name == "complete") {
				t.Fatal(err)
			}
		})
	}
}

func TestLayeredUntrustedCache(t *testing.T) {
	for _, issue := range []string{"archive symlink", "writable file", "directory symlink", "writable directory", "wrong owner"} {
		t.Run(issue, func(t *testing.T) {
			f := newReleaseFixture(t)
			m := f.publish("v1", nil)
			l := m.Layers["platform"]
			path := f.archive(l)
			dir := filepath.Dir(path)
			if issue == "directory symlink" {
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				switch issue {
				case "wrong owner":
					f.cacheUID++
				case "writable directory":
					if err := os.Chmod(dir, 0777); err != nil {
						t.Fatal(err)
					}
				case "archive symlink":
					if err := os.Symlink(f.asset(m.Tag, l.Asset), path); err != nil {
						t.Fatal(err)
					}
				case "writable file":
					putFile(t, path, []byte("untrusted"))
					if err := os.Chmod(path, 0666); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.o.Tag, f.o.Command = m.Tag, Control
			if err := f.artifacts(); err == nil || !strings.Contains(err.Error(), "untrusted") {
				t.Fatal(err)
			}
			if issue == "wrong owner" {
				f.checkRequests()
			} else {
				f.checkDownloads(m, true)
			}
		})
	}
}

func TestPackagedLayersInstallAcrossTags(t *testing.T) {
	f := newReleaseFixture(t)
	art := t.TempDir()
	for _, paths := range layerPaths {
		for _, p := range paths {
			switch p {
			case "setup.sh", "release-tag", "sandboxctl", "sandbox-taskd", composioArchive, customsmolvm.SelfHostQualificationFile:
				continue // the packer supplies the bootstrap and accepts omitted optional tools
			}
			putFile(t, filepath.Join(art, p), []byte("packaged "+p))
		}
	}
	if err := os.Chmod(filepath.Join(art, "deepfork-deploy"), 0755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(art, "krun.c")
	putFile(t, source, []byte(`
void krun_set_hugepage_2mb(void) {}
void krun_set_trusted_memory_merge(void) {}
void krun_import_worker_kernel_cow_anchor_pmd_v1(void) {}
`))
	if out, err := exec.CommandContext(t.Context(), "cc", "-shared", "-o", filepath.Join(art, "libkrun.so"), source).CombinedOutput(); err != nil {
		t.Fatalf("compile VMM fixture: %v\n%s", err, out)
	}
	var worker []tarEntry
	for _, p := range composioFiles {
		body := "packaged " + p
		switch p {
		case "package-lock.json":
			body = `{"lockfileVersion":3,"packages":{"node_modules/@composio/core":{"version":"1.0.0"}}}`
		case "node_modules/@composio/core/package.json":
			body = `{"version":"1.0.0"}`
		}
		worker = append(worker, tarEntry{p, tar.TypeReg, body})
	}
	putFile(t, filepath.Join(art, composioArchive), makeTar(t, worker...))
	pack := func(tag string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "../../packaging/install/selfhost/pack-selfhost-release.sh",
			append([]string{"--tag", tag, "--artifacts-dir", art, "--out-dir", f.asset(tag, "")}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pack %s: %v\n%s", tag, err, out)
		}
	}
	pack("v1", "--allow-unqualified")
	// Use a synthetic report to test the transport and install selection, not
	// to certify the fixture's dummy binaries. Its hashes come from the staging
	// format that the real KVM producer also builds.
	bundle := filepath.Join(t.TempDir(), "runtime")
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "../../packaging/install/selfhost/selfhost_helper.py",
		"build-bundle", "--artifacts-dir", art, "--bundle-dir", bundle)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build bundle: %v\n%s", err, out)
	}
	id, err := manifestIdentity(bundle)
	if err != nil {
		t.Fatal(err)
	}
	name := customsmolvm.SelfHostQualificationFile
	rootArchive := binaryInfo(filepath.Join(art, rootfsArchive))
	disk := "sha256:" + hashBytes([]byte("the measured disk"))
	q := customsmolvm.SelfHostQualification{Schema: "SelfHostQualification/1", BundleDigest: id.Digest,
		WorkerDigest:   "sha256:" + binaryInfo(filepath.Join(art, "runtime/smolvm-resourced")),
		PlatformDigest: "sha256:" + binaryInfo(filepath.Join(art, "platformd")), RootArchive: "sha256:" + rootArchive,
		RootDisk: disk, Checks: map[string]string{"system-lifecycle": disk}}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(art, name), raw)
	pack("v2", "--reuse-manifest", f.asset("v1", manifestName("v1")))
	putFile(t, filepath.Join(art, rootfsArchive), []byte("unmeasured replacement archive"))
	cmd = exec.CommandContext(t.Context(), "../../packaging/install/selfhost/pack-selfhost-release.sh",
		"--tag", "bad", "--artifacts-dir", art, "--out-dir", f.asset("bad", ""), "--allow-unqualified")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "different runtime, platformd or System archive") {
		t.Fatalf("pack with mismatched archive: %v\n%s", err, out)
	}
	m, err := parseManifest(f.asset("v2", manifestName("v2")), "v2")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worker", "vmm-firmware", "rootfs"} {
		if m.Layers[name].ReleaseTag != "v1" {
			t.Fatalf("%s did not reference v1", name)
		}
	}
	f.fetch("v2", All, "")
	layers := []string{"platform", "worker", "vmm-firmware", "rootfs"}
	f.checkDownloads(*m, true, layers...)
	f.verifyFiles(*m, layers...)
	lib := t.TempDir()
	for _, tc := range []struct {
		label, stamp, digest, override string
		want                           bool
	}{
		{"matching imported template", rootArchive, disk, "", true},
		{"old or modified disk", rootArchive, "sha256:" + rootArchive, "", false},
		{"retained custom template", "custom", disk, "", false},
		{"explicit custom image", rootArchive, disk, "/tmp/custom.ext4", false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f.o.SystemImage = tc.override
			putFile(t, filepath.Join(f.o.Etc, "templates.json"), []byte(fmt.Sprintf(`[{"_selfhost_rootfs":%q,"image_digest":%q}]`, tc.stamp, tc.digest)))
			if err := f.installQualification(lib, bundle); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(lib, name))
			if tc.want && (!bytes.Equal(got, raw) || err != nil) || !tc.want && !os.IsNotExist(err) {
				t.Fatalf("installed report %s, err %v, expected present %v", got, err, tc.want)
			}
		})
	}
	if err := f.installComposio(); err != nil {
		t.Fatal(err)
	}
	for _, p := range composioFiles {
		info, err := os.Stat(filepath.Join(f.o.Install, composioInstall, p))
		want := os.FileMode(0644)
		if p == "bin/node" {
			want = 0755
		}
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("installed Composio member %s: %v %v", p, info, err)
		}
	}
}

func TestManifestHTTPErrorDoesNotFallBack(t *testing.T) {
	f := newReleaseFixture(t)
	const tag = "v1"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != releasePrefix+tag+"/"+manifestName(tag) {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	f.client = fixtureClient(server)
	f.o.Tag, f.o.Command = tag, Control
	if err := f.artifacts(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected manifest HTTP error, got %v", err)
	}
}

func TestPartialReleaseWithMissingManifest(t *testing.T) {
	f := newReleaseFixture(t)
	m := f.publish("v1", nil)
	f.fetch(m.Tag, Control, "")
	f.checkDownloads(m, true, "platform")
	if err := os.Remove(filepath.Join(filepath.Dir(f.art), manifestName(m.Tag))); err != nil {
		t.Fatal(err)
	}
	f.fetch(m.Tag, All, "")
	f.checkDownloads(m, true, "worker", "vmm-firmware", "rootfs")
	f.verifyFiles(m, "platform", "worker", "vmm-firmware", "rootfs")
}

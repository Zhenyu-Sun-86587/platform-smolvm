package deployops

import (
	"archive/tar"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"sandbox-platform/internal/buildinfo"
	assets "sandbox-platform/packaging/install/selfhost"
)

//go:embed units/*
var unitFiles embed.FS
var unitTemplates = template.Must(template.ParseFS(unitFiles, "units/*"))

const account = "sandbox-platform"
const unitsDir = "/etc/systemd/system"
const commandLink = "/usr/local/bin/deepfork-deploy"

type engine struct {
	progress                                       func(Progress)
	client                                         *http.Client
	cacheRoot                                      string
	cacheUID                                       uint32 // zero in production; tests can own their private cache
	ctx                                            context.Context
	o                                              Options
	h                                              Host
	art, stage, password, output, adminUID, kvmGID string
	identity                                       struct {
		Serve  string `json:"serve_id"`
		Digest string `json:"bundle_digest"`
		Reader string `json:"state_reader_id"`
	}
	image, rootfsStamp           string
	skipRootfs                   bool
	switched, keepStage          bool
	configBackups                map[string]string
	databases                    []dbBackup
	previous, next               releaseIdentity
	upgradeServe, healthGate     string
	servicesStopped, keepRuntime bool
	moved, installed, active     []string
}

func (e *engine) cmd(name string, args ...string) (string, error) {
	return e.cmdWithInput(nil, name, args...)
}
func (e *engine) cmdWithInput(in io.Reader, name string, args ...string) (string, error) {
	c := exec.CommandContext(e.ctx, name, args...)
	c.Stdin = in
	var out, stderr bytes.Buffer
	c.Stdout = &out
	c.Stderr = &stderr
	err := c.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(out.String())
		}
		if len(detail) > 2400 {
			detail = detail[len(detail)-2400:]
		}
		return "", fmt.Errorf("%s: %w %s", filepath.Base(name), err, detail)
	}
	return strings.TrimSpace(out.String()), nil
}
func (e *engine) run(name string, args ...string) error { _, err := e.cmd(name, args...); return err }
func (e *engine) system(args ...string) error           { return e.run("systemctl", args...) }
func (e *engine) helper(args ...string) (string, error) {
	return e.cmd("python3", append([]string{"-B", filepath.Join(e.o.Install, "lib/selfhost_helper.py")}, args...)...)
}
func copyFile(src, dst string, mode os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return replaceFile(dst, mode, f)
}
func replaceFile(dst string, mode os.FileMode, r io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".deepfork-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, r)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
func writeFile(dst, s string, mode os.FileMode) error {
	return replaceFile(dst, mode, strings.NewReader(s))
}
func (e *engine) artifacts() error {
	o := e.o
	if o.Artifacts != "" {
		base, err := filepath.Abs(o.Artifacts)
		if err != nil {
			return err
		}
		list := []string{base, filepath.Join(base, "build-artifacts"), filepath.Join(base, o.Tag, "build-artifacts")}
		list = append(list, glob(filepath.Join(base, "*", "build-artifacts"))...)
		for _, dir := range list {
			for _, f := range []string{"platformd", "bin/platformd", "runtime/smolvm", "smolvm"} {
				if exists(filepath.Join(dir, f)) {
					e.art = dir
					return e.selectSystemImage()
				}
			}
		}
		return fmt.Errorf("no build artifacts in %s", base)
	}
	if err := e.resolveTag(); err != nil {
		return err
	}
	return e.releaseArtifacts()
}

func (e *engine) fetchRelease(dest string) error {
	o := e.o
	dir, err := os.MkdirTemp(filepath.Dir(dest), ".fetch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	name := "deepfork-smolvm-" + o.Tag + "-linux-amd64.tar.gz"
	if err = e.fetchVerified(e.releasesURL()+"/download/"+o.Tag, dir, name, 0); err != nil {
		return err
	}
	staging := filepath.Join(dir, "release")
	if err = os.Mkdir(staging, 0755); err != nil {
		return err
	}
	if err = e.readWithProgress(filepath.Join(dir, name), T(o.Lang, "Extracting release archive…", "解压发布包…"), func(r io.Reader) error {
		return readReleaseTar(r, func(p string, h *tar.Header, body io.Reader) error {
			_, rel, ok := strings.Cut(p, "/") // legacy tarballs have one top-level directory
			if !ok {
				return nil
			}
			dst := filepath.Join(staging, rel)
			if h.Typeflag == tar.TypeDir {
				return os.MkdirAll(dst, 0755)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return err
			}
			return replaceFile(dst, h.FileInfo().Mode().Perm()&0755, body)
		})
	}); err != nil {
		return err
	}
	if fi, err := os.Lstat(filepath.Join(staging, "platformd")); err != nil || !fi.Mode().IsRegular() {
		return errors.New("release archive has no platformd")
	}
	if err := writeFile(filepath.Join(staging, monolithMarker), name+"\n", 0644); err != nil {
		return err
	}
	// Only an incomplete cache can reach this fetch with an existing dest.
	// Keep it available until the full replacement has been verified.
	old := filepath.Join(dir, "incomplete")
	moved := false
	if err := os.Rename(dest, old); err == nil {
		moved = true
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(staging, dest); err != nil {
		if moved {
			return errors.Join(err, os.Rename(old, dest))
		}
		return err
	}
	e.art = dest
	return nil
}
func (e *engine) unit(name string) error {
	o := e.o
	data := struct {
		Options
		AdminUID, KVMGID string
		Local            bool
		HugeBit, KSMBit  int
	}{o, e.adminUID, e.kvmGID, o.Command == All, bit(o.Huge), bit(o.KSM)}
	var b bytes.Buffer
	if err := unitTemplates.ExecuteTemplate(&b, name, data); err != nil {
		return err
	}
	dir := unitsDir
	if strings.HasSuffix(name, ".conf") {
		dir = "/etc/tmpfiles.d"
	}
	return replaceFile(filepath.Join(dir, name), 0644, &b)
}
func (e *engine) directory(path, owner, mode string) error {
	return e.run("install", "-d", "-m", mode, "-o", strings.Split(owner, ":")[0], "-g", strings.Split(owner, ":")[1], path)
}
func installHelpers(dir string) error {
	for _, name := range []string{"selfhost_helper.py", "selfhost-egress.sh", "kernel-cow-wizard.sh"} {
		b, err := assets.Files.ReadFile(name)
		if err != nil {
			return err
		}
		if err = replaceFile(filepath.Join(dir, name), 0755, bytes.NewReader(b)); err != nil {
			return err
		}
	}
	return nil
}
func (e *engine) prepare() error {
	o := e.o
	if HasConsole(o.Command) {
		info, err := os.Lstat(filepath.Join(e.art, composioArchive))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return errors.Join(errors.New("missing or invalid Composio release archive"), err)
		}
	}
	if _, err := e.cmd("id", "-u", account); err != nil {
		if err = e.run("useradd", "--system", "--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", "--user-group", account); err != nil {
			return err
		}
	}
	if g, err := e.cmd("getent", "group", "kvm"); err == nil && HasWorker(o.Command) {
		parts := strings.Split(g, ":")
		if len(parts) >= 3 {
			e.kvmGID = parts[2]
		}
		if err = e.run("usermod", "-aG", "kvm", account); err != nil {
			return err
		}
	}
	var err error
	e.adminUID, err = e.cmd("id", "-u", account)
	if err != nil {
		return err
	}
	type dir struct{ p, owner, mode string }
	dirs := []dir{{o.Install, "root:root", "755"}, {o.Install + "/bin", "root:root", "755"}, {o.Install + "/lib", "root:root", "755"}, {o.Data, "root:root", "755"}, {o.Etc, "root:" + account, "750"}, {o.Etc + "/tls", "root:" + account, "750"}, {o.Etc + "/worker-manifests", "root:" + account, "750"}, {o.Run, "root:" + account, "755"}, {o.Run + "/api", "root:root", "755"}}
	if HasConsole(o.Command) {
		for _, n := range []string{"platform", "official"} {
			dirs = append(dirs, dir{o.Data + "/" + n, account + ":" + account, "700"})
		}
	}
	if HasWorker(o.Command) {
		if e.kvmGID == "" {
			return errors.New("missing kvm group")
		}
		dirs = append(dirs, dir{o.Data + "/worker", "root:root", "700"}, dir{o.Data + "/serve", "root:root", "755"}, dir{o.Data + "/images", "root:root", "755"}, dir{o.Data + "/guest-relay", account + ":" + account, "755"}, dir{o.Data + "/node", account + ":" + account, "700"}, dir{"/run/smolvm-custom", "root:root", "755"}, dir{"/run/smolvm-custom/managed", "root:root", "711"})
	}
	if err = os.MkdirAll(o.Install, 0755); err != nil {
		return err
	}
	if err = writeFile(o.Install+"/installing", o.Command+"\n", 0600); err != nil {
		return err
	}
	for _, d := range dirs {
		if err = e.directory(d.p, d.owner, d.mode); err != nil {
			return err
		}
	}
	if err = installHelpers(o.Install + "/lib"); err != nil {
		return err
	}
	if err = copyFile("/proc/self/exe", o.Install+"/bin/deepfork-deploy", 0755); err != nil {
		return err
	}
	return e.unit("deepfork-smolvm.conf")
}
func (e *engine) installBin(name, bin string, required bool) error {
	if p := e.releaseBinary(name); p != "" {
		return copyFile(p, filepath.Join(bin, name), 0755)
	}
	if required {
		return fmt.Errorf("missing release binary %s", name)
	}
	return nil
}

func (e *engine) releaseBinary(name string) string {
	for _, p := range []string{filepath.Join(e.art, name), filepath.Join(e.art, "bin", name)} {
		if exists(p) {
			return p
		}
	}
	return ""
}

func (e *engine) installConsoleClient(bin string) error {
	if err := e.installGuestArtifact(bin, "sandboxctl", buildinfo.GuestClientChecksumFile); err != nil {
		return err
	}
	return e.installGuestArtifact(bin, "sandbox-agent-session", buildinfo.GuestAdapterChecksumFile)
}

func (e *engine) installGuestArtifact(bin, name, receiptName string) error {
	var receipt string
	if src := e.releaseBinary(name); src != "" {
		dst := filepath.Join(bin, name)
		if err := copyFile(src, dst, 0755); err != nil {
			return err
		}
		digest := binaryInfo(dst)
		if digest == "" {
			return fmt.Errorf("could not checksum installed %s", name)
		}
		receipt = digest + "\n"
	}
	return writeFile(filepath.Join(bin, receiptName), receipt, 0644)
}
func (e *engine) enable(names ...string) error {
	if err := e.system("daemon-reload"); err != nil {
		return err
	}
	return e.system(append([]string{"enable", "--now"}, names...)...)
}
func (e *engine) handshake() error {
	return e.handshakeUsing(e.o.Install + "/lib/selfhost_helper.py")
}
func (e *engine) handshakeUsing(helper string) error {
	raw, err := e.cmd("python3", "-B", helper, "wait-worker", "--worker-sock", e.o.Run+"/worker.sock", "--serve-sock", e.o.Run+"/api/serve.sock")
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), &e.identity)
}
func (e *engine) worker() error {
	o := e.o
	e.phase("Preparing the Worker runtime bundle…", "正在准备 Worker 运行时包…")
	if _, err := e.helper("build-bundle", "--artifacts-dir", e.art, "--bundle-dir", o.Install+"/runtime"); err != nil {
		return err
	}
	for _, u := range []string{"smolvmdeep.slice", "deepfork-resourced.service", "deepfork-serve.service"} {
		if err := e.unit(u); err != nil {
			return err
		}
	}
	if o.Command == Worker {
		if err := e.installBin("sandbox-node", o.Install+"/bin", true); err != nil {
			return err
		}
	}
	e.phase("Waiting for Worker readiness…", "等待 Worker 启动就绪…")
	if err := e.enable("deepfork-resourced.service", "deepfork-serve.service"); err != nil {
		return err
	}
	return e.handshake()
}
func (e *engine) importImage() error {
	o := e.o
	if e.h.Origin != "" && exists(o.Etc+"/templates.json") && exists(o.Data+"/platform/platform.db") {
		return e.installQualification(o.Install+"/lib", o.Install+"/runtime")
	}
	image := e.systemImage()
	if image != "" {
		b, err := e.importSystemTemplate(image, o.Data+"/images", o.Etc+"/templates.json", "")
		if err != nil {
			return err
		}
		e.image = b.Digest
	} else if !exists(o.Etc + "/templates.json") {
		if err := writeFile(o.Etc+"/templates.json", "[]\n", 0644); err != nil {
			return err
		}
	}
	if err := e.installQualification(o.Install+"/lib", o.Install+"/runtime"); err != nil {
		return err
	}
	if o.Command == Worker {
		pref := fmt.Sprintf("WORKER_IMAGE_DIGEST=%s\nWORKER_ROOT_GENERATION=selfhost-system-root\nWARM_POOL=%d\nWARM_POOL_CPU=%d\nWARM_POOL_MEM=%d\n", e.image, bit(o.Warm), o.WarmCPU, o.WarmMem)
		return writeFile(o.Etc+"/worker-local.env", pref, 0644)
	}
	return nil
}
func (e *engine) login(args ...string) error {
	o := e.o
	params := []string{"query-control", "--config", o.Etc + "/platform.yaml", "--password-file", o.Etc + "/owner-password", "--ca-file", o.Etc + "/tls/ca.pem"}
	_, err := e.helper(append(params, args...)...)
	return err
}
func (e *engine) console() error {
	o := e.o
	var err error
	if err = e.installComposio(); err != nil {
		return err
	}
	if err = e.installBin("platformd", o.Install+"/bin", true); err != nil {
		return err
	}
	if err = e.installConsoleClient(o.Install + "/bin"); err != nil {
		return err
	}
	if exists(o.Etc+"/platform.yaml") && exists(o.Etc+"/owner-password") {
		b, err := os.ReadFile(o.Etc + "/owner-password")
		if err != nil {
			return err
		}
		e.password = strings.TrimSuffix(string(b), "\n")
		if !exists(o.Etc + "/owner.env") {
			if err = writeFile(o.Etc+"/owner.env", "SANDBOX_OWNER_USER=owner\n", 0600); err != nil {
				return err
			}
		}
		if _, err = e.helper("ensure-named-service-tls", "--config", o.Etc+"/platform.yaml", "--tls-dir", o.Etc+"/tls"); err != nil {
			return err
		}
		if err = e.tlsPermissions(); err != nil {
			return err
		}
		return e.startConsole()
	}
	cert, key := o.Cert, o.Key
	if cert == "" && strings.HasPrefix(o.Origin, "https://") {
		uri, _ := url.Parse(o.Origin)
		origin := uri.Hostname()
		_, err = e.helper("gen-server-tls", "--tls-dir", o.Etc+"/tls", "--host", e.h.IP, "--host", origin, "--apps-domain", o.AppsDomain)
		if err != nil {
			return err
		}
		cert = o.Etc + "/tls/server.pem"
		key = o.Etc + "/tls/server.key"
	}
	if o.Cert != "" {
		// The service account needs traversal and read access to the deployed pair.
		cert = o.Etc + "/tls/console.pem"
		key = o.Etc + "/tls/console.key"
		if err = copyFile(o.Cert, cert, 0644); err != nil {
			return err
		}
		if err = copyFile(o.Key, key, 0640); err != nil {
			return err
		}
	}
	if !exists(o.Etc + "/tls/ca.pem") {
		if _, err = e.helper("gen-ca", "--tls-dir", o.Etc+"/tls"); err != nil {
			return err
		}
	}
	if err = e.tlsPermissions(); err != nil {
		return err
	}
	e.password = o.Password
	if e.password == "" {
		e.password, err = NewPassword()
		if err != nil {
			return err
		}
	}
	if err = writeFile(o.Etc+"/owner-password", e.password+"\n", 0600); err != nil {
		return err
	}
	if err = e.run("chown", account+":"+account, o.Etc+"/owner-password"); err != nil {
		return err
	}
	if err = writeFile(o.Etc+"/owner-username", o.User+"\n", 0640); err != nil {
		return err
	}
	// systemd's EnvironmentFile supports single-quoted strings and concatenation; use double quotes.
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(o.User)
	if err = writeFile(o.Etc+"/owner.env", "SANDBOX_OWNER_USER=\""+escaped+"\"\n", 0600); err != nil {
		return err
	}
	if !exists(o.Etc + "/templates.json") {
		if err = writeFile(o.Etc+"/templates.json", "[]\n", 0644); err != nil {
			return err
		}
	}
	args := []string{"write-platform-config", "--out", o.Etc + "/platform.yaml", "--state-dir", o.Data + "/platform", "--templates-file", o.Etc + "/templates.json", "--listen", o.Listen, "--public-origin", o.Origin, "--tls-cert", cert, "--tls-key", key, "--apps-domain", o.AppsDomain, "--official-sock", o.Run + "/official.sock", "--official-data-dir", o.Data + "/official"}
	if o.Command == All {
		args = append(args, "--serve-id", e.identity.Serve, "--bundle-digest", e.identity.Digest, "--state-reader-id", e.identity.Reader, "--serve-sock", o.Run+"/api/serve.sock", "--worker-sock", o.Run+"/worker.sock", "--guest-relay-dir", o.Data+"/guest-relay", "--manifest", o.Install+"/runtime/runtime-bundle.json")
		if o.Warm && e.image != "" {
			args = append(args, "--enable-warm-pool", "--warm-pool-cpu", strconv.Itoa(o.WarmCPU), "--warm-pool-mem", strconv.Itoa(o.WarmMem))
		}
	}
	if _, err = e.helper(args...); err != nil {
		return err
	}
	if err = e.run("chown", "root:"+account, o.Etc+"/platform.yaml", o.Etc+"/templates.json"); err != nil {
		return err
	}
	return e.startConsole()
}
func (e *engine) startConsole() error {
	o := e.o
	if err := e.run(o.Install+"/bin/platformd", "-config", o.Etc+"/platform.yaml", "-check-config"); err != nil {
		return err
	}
	if err := e.unit("deepfork-platformd.service"); err != nil {
		return err
	}
	e.phase("Waiting for Control Plane readiness…", "等待 Control Plane 启动就绪…")
	if err := e.enable("deepfork-platformd.service"); err != nil {
		return err
	}
	if o.Command == All {
		return e.login("--init-local-ratios")
	}
	return e.login()
}
func (e *engine) tlsPermissions() error {
	for _, p := range glob(e.o.Etc + "/tls/*") {
		if err := e.run("chown", "root:"+account, p); err != nil {
			return err
		}
		if strings.HasSuffix(p, ".key") {
			if err := os.Chmod(p, 0640); err != nil {
				return err
			}
		}
	}
	return nil
}
func (e *engine) verifyMemoryHighInfinity() error {
	if !HasWorker(e.h.Role) {
		return nil
	}
	for _, unit := range []string{"smolvmdeep.slice", "deepfork-resourced.service", "deepfork-serve.service"} {
		out, err := e.cmd("systemctl", "show", "-p", "LoadState", "-p", "MemoryHigh", unit)
		if err != nil {
			return fmt.Errorf("inspect %s cgroup invariant: %w", unit, err)
		}
		var loadState, memHigh string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if v, ok := strings.CutPrefix(line, "LoadState="); ok {
				loadState = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "MemoryHigh="); ok {
				memHigh = strings.TrimSpace(v)
			}
		}
		if loadState != "loaded" {
			return fmt.Errorf("%s LoadState=%q (expected loaded)", unit, loadState)
		}
		if memHigh != "infinity" {
			return fmt.Errorf("%s MemoryHigh=%q (expected infinity)", unit, memHigh)
		}
	}
	return nil
}
func (e *engine) finish() error {
	o := e.o
	for _, s := range Probe(e.ctx, o).RequiredServices() {
		if s.State != "active" {
			return fmt.Errorf("%s is %s", s.Unit, s.State)
		}
	}
	if err := e.verifyMemoryHighInfinity(); err != nil {
		return err
	}
	if err := e.recordRelease(); err != nil {
		return err
	}
	return os.Remove(o.Install + "/installing")
}
func (e *engine) recordRelease() error {
	o := e.o
	if _, err := os.Lstat(commandLink); os.IsNotExist(err) {
		if err = os.Symlink(o.Install+"/bin/deepfork-deploy", commandLink); err != nil {
			return err
		}
	}
	layout, _ := json.Marshal(struct{ Install, Etc, Data, Run string }{o.Install, o.Etc, o.Data, o.Run})
	if err := writeFile(o.Install+"/deploy-layout.json", string(layout)+"\n", 0644); err != nil {
		return err
	}
	version := o.Tag
	if o.Artifacts != "" && version == DefaultTag {
		version = fallback(read(filepath.Join(e.art, "release-tag")), "local build")
	}
	return writeFile(o.Install+"/release-tag", version+"\n", 0644)
}

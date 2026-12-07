package deployops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/runtime/customsmolvm"

	assets "sandbox-platform/packaging/install/selfhost"
)

func (e *engine) pairExport() error {
	o := e.o
	_, err := e.helper("pair-export", "--config", o.Etc+"/platform.yaml", "--password-file", o.Etc+"/owner-password", "--tls-dir", o.Etc+"/tls", "--worker-id", o.WorkerID, "--worker-name", o.WorkerName, "--worker-endpoint", o.Endpoint, "--runtime-id", o.RuntimeID, "--out", o.Bundle)
	if err != nil {
		return err
	}
	if err = e.tlsPermissions(); err != nil {
		return err
	}
	if o.SSH == "" {
		e.output = fmt.Sprintf("1. %s → %s\n2. sudo deepfork-deploy pair-import --pair-bundle %s\n3. sudo deepfork-deploy pair-bind --receipt %s", o.Bundle, o.Endpoint, filepath.Base(o.Bundle), "node-ready-"+o.WorkerID+".json")
	}
	return nil
}
func (e *engine) pairImport() error {
	o := e.o
	o.Command = "pair-import"
	if err := o.Validate(); err != nil {
		return err
	}
	meta := words(read(o.Etc + "/worker-local.env"))
	args := []string{"pair-import", "--pair-bundle", o.Bundle, "--tls-dir", o.Etc + "/tls/node", "--serve-sock", o.Run + "/api/serve.sock", "--worker-sock", o.Run + "/worker.sock", "--guest-relay-dir", o.Data + "/guest-relay", "--manifest", o.Install + "/runtime/runtime-bundle.json", "--node-state-dir", o.Data + "/node", "--node-config", o.Etc + "/node.yaml", "--root-generation-id", fallback(meta["WORKER_ROOT_GENERATION"], "selfhost-system-root"), "--image-digest", meta["WORKER_IMAGE_DIGEST"], "--receipt-out", o.Receipt}
	if _, err := e.helper(args...); err != nil {
		return err
	}
	if err := e.run("chown", "-R", "root:"+account, o.Etc+"/tls/node", o.Etc+"/node.yaml"); err != nil {
		return err
	}
	if err := e.unit("deepfork-node.service"); err != nil {
		return err
	}
	if err := e.enable("deepfork-node.service"); err != nil {
		return err
	}
	if err := e.system("restart", "deepfork-node.service"); err != nil {
		return err
	}
	e.output = "sudo deepfork-deploy pair-bind --receipt " + o.Receipt
	return nil
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func (e *engine) pairSSH() error {
	o := e.o
	remote := func(cmd string) (string, error) { return e.cmd("ssh", "-o", "BatchMode=yes", "--", o.SSH, cmd) }
	dir, err := remote("mktemp -d /tmp/deepfork-pair.XXXXXXXX")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(dir, "/tmp/deepfork-pair.") || !unitPath.MatchString(dir) {
		return errors.New("invalid SSH staging directory")
	}
	defer remote("rm -rf -- " + shellQuote(dir))
	p := dir + "/bundle.tar.gz"
	receipt := dir + "/receipt.json"
	file, err := filepath.Abs(o.Bundle)
	if err != nil {
		return err
	}
	if err = e.run("scp", "-B", "--", file, o.SSH+":"+p); err != nil {
		return err
	}
	// A private directory belongs to the SSH user. Read the root-owned receipt via sudo.
	raw, err := remote("sudo -n deepfork-deploy pair-import --yes --pair-bundle " + shellQuote(p) + " --receipt " + shellQuote(receipt) + " >/dev/null && sudo -n cat -- " + shellQuote(receipt))
	if err != nil {
		return err
	}
	defer remote("sudo -n rm -f -- " + shellQuote(receipt))
	if !json.Valid([]byte(raw)) {
		return errors.New("worker returned an invalid receipt")
	}
	if o.Receipt == "" {
		o.Receipt = filepath.Join(os.TempDir(), "node-ready-"+o.WorkerID+".json")
	}
	if err = writeFile(o.Receipt, raw+"\n", 0600); err != nil {
		return err
	}
	e.o.Receipt = o.Receipt
	return e.pairBind()
}
func (e *engine) pairBind() (err error) {
	o := e.o
	cfg := o.Etc + "/platform.yaml"
	orig, err := os.ReadFile(cfg)
	if err != nil {
		return err
	}
	catalog := o.Etc + "/templates.json"
	templates, err := os.ReadFile(catalog)
	if err != nil {
		return err
	}
	// Keep the old route, manifest and catalog together on a failed validation or handshake.
	var receipt pairReceipt
	b, err := os.ReadFile(o.Receipt)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, &receipt) != nil || !identifier.MatchString(receipt.Worker) {
		return errors.New("invalid worker receipt")
	}
	if handled, err := e.renewPair(orig, receipt); handled || err != nil {
		return err
	}
	manifest := o.Etc + "/worker-manifests/" + receipt.Worker + "-runtime-bundle.json"
	previous, manifestErr := os.ReadFile(manifest)
	if manifestErr != nil && !os.IsNotExist(manifestErr) {
		return manifestErr
	}
	defer func() {
		if err == nil {
			return
		}
		restore := writeFile(cfg, string(orig), 0640)
		restore = errors.Join(restore, writeFile(catalog, string(templates), 0644))
		if manifestErr == nil {
			restore = errors.Join(restore, writeFile(manifest, string(previous), 0644))
		} else if exists(manifest) {
			restore = errors.Join(restore, os.Remove(manifest))
		}
		restore = errors.Join(restore, e.run("chown", "root:"+account, cfg, catalog), e.system("restart", "deepfork-platformd.service"))
		err = errors.Join(err, restore)
	}()
	if _, err = e.helper("pair-bind", "--config", cfg, "--receipt", o.Receipt, "--tls-dir", o.Etc+"/tls", "--manifests-dir", o.Etc+"/worker-manifests"); err != nil {
		return err
	}
	if err = e.run("chown", "root:"+account, cfg, catalog, manifest); err != nil {
		return err
	}
	if err = e.run(o.Install+"/bin/platformd", "-config", cfg, "-check-config"); err != nil {
		return err
	}
	if err = e.system("restart", "deepfork-platformd.service"); err != nil {
		return err
	}
	return e.login("--wait-worker", receipt.Worker)
}

// KernelRelease is the default image selected by the one-shot installer.
const KernelRelease = "6.18.65-smolvm-cow-pmd-ksm"
const kernelAsset = "linux-image-" + KernelRelease + "-amd64.deb"

func (e *engine) kernel() error {
	o := e.o
	if e.h.StockKernel() && (o.Verify || o.Promote && o.Apply) {
		if release := e.h.ArmedKernel; release != "" {
			return fmt.Errorf(T(o.Lang, "Run sudo reboot to boot %s, then verify or promote it.", "请先执行 sudo reboot 进入 %s，再运行验证或设为默认。"), release)
		}
		return errors.New(T(o.Lang, "Set up the one-shot test boot first, then run sudo reboot before verifying or promoting.", "请先设好单次试启动，再执行 sudo reboot 进入新内核后验证或设为默认。"))
	}
	if o.Apply && !o.Verify && !o.Rollback && !o.Promote && o.Deb == "" {
		return e.installKernel("/boot")
	}
	return e.kernelWizard(o.Deb)
}

// The script also serves standalone users, so it owns local package discovery.
func (e *engine) installKernel(boot string) error {
	image, err := os.Stat(filepath.Join(boot, "vmlinuz-"+KernelRelease))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var deb string
	if image == nil || image.Size() == 0 {
		deb, err = runKernelWizard(e.ctx, e.o.Artifacts, "--find-deb")
		if err != nil {
			return err
		}
		if deb == "" {
			if err = e.resolveTag(); err != nil {
				return err
			}
			dir, err := os.MkdirTemp("", "deepfork-kernel-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			if err = e.fetchVerified(e.releasesURL()+"/download/"+e.o.Tag, dir, kernelAsset, 0); err != nil {
				return err
			}
			deb = filepath.Join(dir, kernelAsset)
		}
	}
	e.phase("Preparing the one-shot kernel boot…", "正在准备内核单次试启动…")
	return e.kernelWizard(deb)
}

func (e *engine) kernelWizard(deb string) error {
	o := e.o
	var args []string
	if o.Apply {
		args = append(args, "--apply")
	} else {
		args = append(args, "--dry-run")
	}
	if o.Rollback {
		args = append(args, "--rollback")
	}
	if o.Promote {
		args = append(args, "--promote")
	}
	if o.Verify {
		args = append(args, "--verify")
	}
	if deb != "" {
		args = append(args, "--deb", deb)
	}
	if o.Stock != "" {
		args = append(args, "--stock-release", o.Stock)
	}
	var err error
	e.output, err = runKernelWizard(e.ctx, e.o.Artifacts, args...)
	return err
}
func runKernelWizard(ctx context.Context, artifacts string, args ...string) (string, error) {
	script, err := assets.Files.ReadFile("kernel-cow-wizard.sh")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "bash", append([]string{"-s", "--"}, args...)...)
	if artifacts != "" {
		cmd.Env = append(os.Environ(), "ARTIFACTS_DIR="+artifacts)
	}
	cmd.Stdin = bytes.NewReader(script)
	out, err := cmd.CombinedOutput()
	output := strings.TrimSuffix(string(out), "\n")
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, output)
	}
	return output, nil
}

func (e *engine) stageUpgrade() error {
	o := e.o
	dir, err := os.MkdirTemp(o.Install, ".upgrade-")
	if err != nil {
		return err
	}
	e.stage = dir
	for _, p := range []string{"new/bin", "new/lib", "old"} {
		if err = os.MkdirAll(filepath.Join(dir, p), 0755); err != nil {
			return err
		}
	}
	if err = installHelpers(dir + "/new/lib"); err != nil {
		return err
	}
	bin := dir + "/new/bin"
	if err = e.installBin("deepfork-deploy", bin, false); err != nil {
		return err
	}
	if !exists(bin + "/deepfork-deploy") {
		if err = copyFile("/proc/self/exe", bin+"/deepfork-deploy", 0755); err != nil {
			return err
		}
	}
	if HasConsole(e.h.Role) {
		if err = e.installBin("platformd", bin, true); err != nil {
			return err
		}
	}
	if e.h.Role == Worker || exists(o.Install+"/bin/sandbox-node") {
		if err = e.installBin("sandbox-node", bin, true); err != nil {
			return err
		}
	}
	if HasConsole(e.h.Role) {
		if err = e.installConsoleClient(bin); err != nil {
			return err
		}
	} else if err = e.installBin("sandboxctl", bin, false); err != nil {
		return err
	}
	if err = e.installBin("sandbox-taskd", bin, false); err != nil {
		return err
	}
	if HasWorker(e.h.Role) {
		if !e.skipRootfs && e.systemImage() == "" {
			return errors.New("Worker upgrade requires the Debian system image")
		}
		if err = e.run("python3", "-B", dir+"/new/lib/selfhost_helper.py", "build-bundle", "--artifacts-dir", e.art, "--bundle-dir", dir+"/new/runtime"); err != nil {
			return err
		}
		if e.skipRootfs {
			if err = e.installQualification(dir+"/new/lib", dir+"/new/runtime"); err != nil {
				return err
			}
		}
	}
	if HasConsole(e.h.Role) {
		if err = e.extractComposio(dir + "/new/" + composioInstall); err != nil {
			return err
		}
		if err = e.run(bin+"/platformd", "-config", o.Etc+"/platform.yaml", "-check-config"); err != nil {
			return err
		}
	}
	return nil
}
func (e *engine) changingServices() []string {
	if !e.keepRuntime {
		return e.active
	}
	var changed []string
	for _, unit := range e.active {
		if unit != "deepfork-serve.service" && unit != "deepfork-resourced.service" {
			changed = append(changed, unit)
		}
	}
	return changed
}
func (e *engine) startActive() error {
	units := e.changingServices()
	if len(units) == 0 {
		return nil
	}
	return e.startUpgradeServices(units...)
}
func (e *engine) startUpgradeServices(units ...string) error {
	if e.servicesStopped && (slices.Contains(units, "deepfork-resourced.service") || slices.Contains(units, "deepfork-serve.service")) {
		if err := e.refreshWorkerMemoryLimit(); err != nil {
			return err
		}
	}
	return e.system(append([]string{"start"}, units...)...)
}
func (e *engine) switchUpgrade() error {
	for _, s := range e.h.RequiredServices() {
		if s.State == "active" {
			e.active = append(e.active, s.Unit)
		}
	}
	if HasWorker(e.h.Role) {
		if err := e.prepareBundleUpgrade(); err != nil {
			return err
		}
	}
	e.switched = true
	e.servicesStopped = true
	if units := e.changingServices(); len(units) > 0 {
		if err := e.system(append([]string{"stop"}, units...)...); err != nil {
			return err
		}
	}
	if HasConsole(e.h.Role) && e.upgradeServe == "" {
		cfg, err := config.Load(e.o.Etc + "/platform.yaml")
		if err != nil {
			return err
		}
		if err = e.backupDatabase(cfg.Database.Path, "platform.db"); err != nil {
			return err
		}
	}
	if e.upgradeServe != "" {
		if err := e.backupDatabase(filepath.Join(e.o.Data, "worker", "catalog.sqlite"), "catalog.sqlite"); err != nil {
			return err
		}
	}
	var names []string
	for _, dir := range []string{"bin", "lib"} {
		list, err := os.ReadDir(e.stage + "/new/" + dir)
		if err != nil {
			return err
		}
		for _, f := range list {
			names = append(names, dir+"/"+f.Name())
		}
	}
	qualification := "lib/" + customsmolvm.SelfHostQualificationFile
	if HasWorker(e.h.Role) && !slices.Contains(names, qualification) {
		names = append(names, qualification) // remove a stale receipt, with rollback support
	}
	if HasWorker(e.h.Role) && !e.keepRuntime {
		names = append(names, "runtime")
	}
	if HasConsole(e.h.Role) {
		names = append(names, composioInstall)
	}
	for _, name := range names {
		dst := e.o.Install + "/" + name
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		old := e.stage + "/old/" + name
		if exists(dst) {
			if err := os.MkdirAll(filepath.Dir(old), 0755); err != nil {
				return err
			}
			if err := os.Rename(dst, old); err != nil {
				return err
			}
			e.moved = append(e.moved, name)
		}
		if name == qualification && !exists(e.stage+"/new/"+name) {
			continue
		}
		if err := os.Rename(e.stage+"/new/"+name, dst); err != nil {
			return err
		}
		e.installed = append(e.installed, name)
	}
	if HasWorker(e.h.Role) && !e.keepRuntime {
		if err := e.updatePins(); err != nil {
			return err
		}
	}
	if e.upgradeServe != "" {
		if err := e.workerUpgrade(e.o.Install+"/runtime/smolvm-resourced", e.o.Install+"/runtime", false); err != nil {
			return err
		}
		if HasConsole(e.h.Role) {
			if err := e.platformUpgrade(e.o.Install+"/bin/platformd", false); err != nil {
				return err
			}
			if err := e.beginUpgradeHealth(); err != nil {
				return err
			}
		}
	}
	if HasWorker(e.h.Role) && !e.skipRootfs {
		if err := e.upgradeSystemImage(); err != nil {
			return err
		}
		if err := e.installQualification(e.o.Install+"/lib", e.o.Install+"/runtime"); err != nil {
			return err
		}
		if exists(filepath.Join(e.o.Install, qualification)) {
			e.installed = append(e.installed, qualification)
		}
	}
	return e.startActive()
}
func (e *engine) verifyUpgrade() error {
	if slices.Contains(e.active, "deepfork-serve.service") {
		if err := e.handshake(); err != nil {
			return err
		}
	}
	if e.upgradeServe != "" && (e.identity.Serve != e.upgradeServe || e.identity.Digest != e.next.Digest || e.identity.Reader != e.next.Contracts.Reader) {
		return errors.New("upgraded Serve handshake differs from approved instance, bundle or reader")
	}
	if slices.Contains(e.active, "deepfork-platformd.service") {
		if err := e.login(); err != nil {
			return err
		}
	}
	for _, s := range e.active {
		if err := e.system("is-active", "--quiet", s); err != nil {
			return err
		}
	}
	if err := e.verifyMemoryHighInfinity(); err != nil {
		return err
	}
	if err := e.recordRelease(); err != nil {
		return err
	}
	if e.healthGate != "" {
		if err := os.Remove(e.healthGate); err != nil {
			return err
		}
	}
	e.switched = false
	return nil
}
func (e *engine) restoreUpgrade() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e.ctx = ctx
	if !e.servicesStopped {
		return e.startActive()
	}
	if units := e.changingServices(); len(units) > 0 {
		if err := e.system(append([]string{"stop"}, units...)...); err != nil {
			e.keepStage = true
			return fmt.Errorf("stop services before restoring %s: %w", e.stage, err)
		}
	}
	var err error
	for _, n := range e.installed {
		err = errors.Join(err, os.RemoveAll(e.o.Install+"/"+n))
	}
	for _, n := range e.moved {
		err = errors.Join(err, os.Rename(e.stage+"/old/"+n, e.o.Install+"/"+n))
	}
	for path, backup := range e.configBackups {
		b, x := os.ReadFile(backup)
		if x == nil {
			x = replaceConfig(path, b)
		}
		err = errors.Join(err, x)
	}
	for _, database := range e.databases {
		err = errors.Join(err, e.run("python3", "-c", sqliteBackup, database.copy, database.path, "rw"))
	}
	if e.healthGate != "" {
		err = errors.Join(err, os.Remove(e.healthGate))
	}
	if err == nil {
		err = e.startActive()
	}
	if err != nil {
		e.keepStage = true
		return fmt.Errorf("restore previous release from %s: %w", e.stage, err)
	}
	return nil
}

func (e *engine) uninstall() error {
	o := e.o
	if e.h.Role == "" {
		return errors.New("no installed role at the selected paths")
	}
	var saved struct{ Install, Etc, Data, Run string }
	if b, err := os.ReadFile(o.Install + "/deploy-layout.json"); err == nil {
		if json.Unmarshal(b, &saved) != nil || saved.Install != o.Install || saved.Etc != o.Etc || saved.Data != o.Data || saved.Run != o.Run {
			return errors.New("directory flags differ from the installed layout")
		}
	} else if d := Defaults(); o.Install != d.Install || o.Etc != d.Etc || o.Run != d.Run || o.Data != d.Data {
		return errors.New("cannot verify legacy installation at custom paths")
	}
	var installedUnits []string
	for _, unit := range []string{"deepfork-guest-egress.timer", "deepfork-guest-egress.path", "deepfork-guest-egress.service", "deepfork-platformd.service", "deepfork-node.service", "deepfork-serve.service", "deepfork-resourced.service", "smolvmdeep.slice"} {
		if !exists(filepath.Join(unitsDir, unit)) {
			continue
		}
		if err := e.system("stop", unit); err != nil {
			return err
		}
		installedUnits = append(installedUnits, unit)
	}
	if o.Purge && HasWorker(e.h.Role) {
		if err := unmountWorkerNetworkPins(o.Data); err != nil {
			return err
		}
	}
	for _, unit := range installedUnits {
		if unit != "smolvmdeep.slice" {
			if err := e.system("disable", unit); err != nil {
				return err
			}
		}
		if err := os.Remove(filepath.Join(unitsDir, unit)); err != nil {
			return err
		}
	}
	if err := os.Remove("/etc/tmpfiles.d/deepfork-smolvm.conf"); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := e.system("daemon-reload"); err != nil {
		return err
	}
	if target, _ := os.Readlink(commandLink); target == o.Install+"/bin/deepfork-deploy" {
		if err := os.Remove(commandLink); err != nil {
			return err
		}
	}
	dirs := []string{o.Install, o.Run}
	if o.Purge {
		dirs = append(dirs, o.Etc, o.Data)
	}
	for _, p := range dirs {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

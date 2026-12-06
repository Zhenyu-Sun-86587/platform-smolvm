package deployops

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"sandbox-platform/internal/runtime/customsmolvm"
)

const customSystemImage = "custom"

func (e *engine) selectSystemImage() error {
	e.skipRootfs = false
	if e.o.SystemImage != "" {
		e.rootfsStamp = customSystemImage
		return nil
	}
	if e.rootfsStamp == "" && e.art != "" && (HasWorker(e.o.Command) || e.o.Command == "upgrade" && HasWorker(e.h.Role)) {
		if image := e.systemImage(); strings.HasSuffix(image, ".tar.gz") {
			e.rootfsStamp = binaryInfo(image)
		}
	}
	if e.o.Command != "upgrade" || !HasWorker(e.h.Role) {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(e.o.Etc, "templates.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var templates []struct {
		Stamp string `json:"_selfhost_rootfs"`
	}
	if err := json.Unmarshal(raw, &templates); err != nil {
		return err
	}
	for _, template := range templates {
		if template.Stamp == customSystemImage || template.Stamp != "" && template.Stamp == e.rootfsStamp {
			e.skipRootfs = true
			break
		}
	}
	return nil
}

func (e *engine) systemImage() string {
	if e.o.SystemImage != "" {
		return e.o.SystemImage
	}
	for _, name := range []string{"guest/system-debian.ext4", rootfsArchive, "system-debian.tar.gz"} {
		if path := filepath.Join(e.art, name); exists(path) {
			return path
		}
	}
	return ""
}

// Bind to the template actually imported (including when an upgrade reuses it).
func (e *engine) installQualification(lib, bundle string) error {
	name := customsmolvm.SelfHostQualificationFile
	dst := filepath.Join(lib, name)
	remove := func() error {
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	src := filepath.Join(e.art, name)
	q, err := customsmolvm.ReadSelfHostQualification(src)
	if os.IsNotExist(err) || e.o.SystemImage != "" {
		return remove()
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(e.o.Etc, "templates.json"))
	if err != nil {
		return err
	}
	type templateReceipt struct {
		Stamp string `json:"_selfhost_rootfs"`
		Disk  string `json:"image_digest"`
	}
	var templates []templateReceipt
	if err := json.Unmarshal(raw, &templates); err != nil {
		return err
	}
	if !slices.ContainsFunc(templates, func(t templateReceipt) bool {
		return "sha256:"+t.Stamp == q.RootArchive && t.Disk == q.RootDisk
	}) {
		return remove()
	}
	id, err := manifestIdentity(bundle)
	if err != nil {
		return err
	}
	if q.BundleDigest != id.Digest || q.PlatformDigest != "sha256:"+binaryInfo(e.releaseBinary("platformd")) {
		return remove()
	}
	return copyFile(src, dst, 0444)
}

type importedSystemTemplate struct {
	ID         string `json:"template_id"`
	PreviousID string `json:"previous_template_id"`
	Digest     string `json:"image_digest"`
	Generation string `json:"root_generation_id"`
	Serve      string `json:"serve_id"`
}

func (e *engine) importSystemTemplate(image, scratch, destination, previous string) (importedSystemTemplate, error) {
	e.phase("Extracting and importing the Debian system image…", "解压并导入 Debian 系统镜像…")
	args := []string{"import-template", "--worker-sock", e.o.Run + "/worker.sock", "--serve-sock", e.o.Run + "/api/serve.sock",
		"--images-dir", scratch, "--system-image", image, "--templates-out", destination, "--rootfs-stamp", e.rootfsStamp}
	if previous != "" {
		args = append(args, "--templates-from", previous)
	}
	var result importedSystemTemplate
	out, err := e.helper(args...)
	if err == nil {
		err = json.Unmarshal([]byte(out), &result)
	}
	return result, err
}

func (e *engine) upgradeSystemImage() error {
	image := e.systemImage()
	if !slices.Contains(e.active, "deepfork-serve.service") {
		return errors.New("start the installed Serve before upgrading its system image")
	}
	if !e.keepRuntime {
		if err := e.startUpgradeServices("deepfork-serve.service"); err != nil {
			return err
		}
	}
	catalog := filepath.Join(e.o.Etc, "templates.json")
	staged := filepath.Join(e.stage, "templates.json")
	result, err := e.importSystemTemplate(image, filepath.Join(e.stage, "image"), staged, catalog)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(staged)
	if err != nil {
		return err
	}
	if err := e.changeUpgradeConfig(catalog, raw); err != nil {
		return err
	}
	if result.ID == result.PreviousID {
		return nil
	}
	if e.h.Role == Worker {
		path := filepath.Join(e.o.Etc, "worker-local.env")
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			key, _, _ := strings.Cut(line, "=")
			switch key {
			case "WORKER_IMAGE_DIGEST":
				lines[i] = key + "=" + result.Digest
			case "WORKER_ROOT_GENERATION":
				lines[i] = key + "=" + result.Generation
			}
		}
		return e.changeUpgradeConfig(path, []byte(strings.Join(lines, "\n")))
	}
	return e.updateWarmTemplate(filepath.Join(e.o.Etc, "platform.yaml"), result)
}

func (e *engine) updateWarmTemplate(path string, result importedSystemTemplate) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	profiles, _ := cfg["warm_pool"].([]any)
	changed := false
	for _, item := range profiles {
		profile, _ := item.(map[string]any)
		if profile["template_id"] == result.PreviousID && profile["runtime_instance_id"] == result.Serve {
			profile["template_id"] = result.ID
			changed = true
		}
	}
	if !changed {
		return nil
	}
	updated, err := encodeConfig(raw, cfg)
	if err != nil {
		return err
	}
	return e.changeUpgradeConfig(path, updated)
}

func (e *engine) changeUpgradeConfig(path string, updated []byte) error {
	if e.configBackups[path] == "" {
		if e.configBackups == nil {
			e.configBackups = make(map[string]string)
		}
		backup := filepath.Join(e.stage, "old", filepath.Base(path))
		if err := copyFile(path, backup, 0600); err != nil {
			return err
		}
		e.configBackups[path] = backup
	}
	return replaceConfig(path, updated)
}

func encodeConfig(raw []byte, cfg map[string]any) ([]byte, error) {
	if json.Valid(raw) {
		data, err := json.MarshalIndent(cfg, "", "  ")
		return append(data, '\n'), err
	}
	return yaml.Marshal(cfg)
}

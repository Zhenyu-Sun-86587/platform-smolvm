package deployops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"gopkg.in/yaml.v3"

	"sandbox-platform/internal/config"
)

type releaseIdentity struct {
	Digest    string `json:"bundle_digest"`
	Contracts struct {
		Reader string `json:"state_reader_id"`
	} `json:"contracts"`
}

func manifestIdentity(dir string) (id releaseIdentity, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "runtime-bundle.json"))
	if err != nil {
		return id, err
	}
	err = json.Unmarshal(b, &id)
	if err == nil && (id.Digest == "" || id.Contracts.Reader == "") {
		err = errors.New("runtime manifest missing bundle or reader identity")
	}
	return id, err
}

// Refresh only the generated pins for the runtime replaced on this machine.
// Remote workers, operator routes and the rest of the configuration keep their values.
func updatedPins(raw []byte, manifest string, previous, next releaseIdentity) ([]byte, error) {
	return refreshPins(raw, manifest, previous, next, "")
}

func refreshPins(raw []byte, manifest string, previous, next releaseIdentity, remoteWorker string) ([]byte, error) {
	if previous == next {
		return nil, nil
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	runtime, _ := cfg["runtime"].(map[string]any)
	changed := false
	groups := []any{runtime["custom"], cfg["routes"]}
	if remoteWorker != "" {
		groups = nil
		nodes, _ := cfg["nodes"].([]any)
		for _, entry := range nodes {
			node, _ := entry.(map[string]any)
			if node["worker_id"] == remoteWorker {
				groups = append(groups, node["routes"])
			}
		}
	}
	for _, group := range groups {
		rows, _ := group.([]any)
		for _, row := range rows {
			route, _ := row.(map[string]any)
			if route["manifest"] != manifest {
				continue
			}
			if route["bundle_digest"] != previous.Digest || route["state_reader_id"] != previous.Contracts.Reader {
				return nil, fmt.Errorf("configured pins differ from installed manifest %s", manifest)
			}
			route["bundle_digest"] = next.Digest
			route["state_reader_id"] = next.Contracts.Reader
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	if json.Valid(raw) {
		b, e := json.MarshalIndent(cfg, "", "  ")
		return append(b, '\n'), e
	}
	return yaml.Marshal(cfg)
}
func replaceConfig(path string, data []byte) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	// Prepare ownership and mode before atomically publishing the replacement.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".deploy-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		owner := fi.Sys().(*syscall.Stat_t)
		err = tmp.Chown(int(owner.Uid), int(owner.Gid))
	}
	if err == nil {
		err = tmp.Chmod(fi.Mode().Perm())
	}
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
func (e *engine) updatePins() error {
	prev, err := manifestIdentity(e.stage + "/old/runtime")
	if err != nil {
		return err
	}
	next, err := manifestIdentity(e.o.Install + "/runtime")
	if err != nil {
		return err
	}
	if prev == next {
		return nil
	}
	e.configBackups = make(map[string]string)
	for _, name := range []string{"platform.yaml", "node.yaml"} {
		path := filepath.Join(e.o.Etc, name)
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		updated, err := updatedPins(raw, e.o.Install+"/runtime/runtime-bundle.json", prev, next)
		if err != nil {
			return err
		}
		if updated == nil {
			continue
		}
		backup := e.stage + "/old/" + name
		if err = replaceFile(backup, 0600, bytes.NewReader(raw)); err != nil {
			return err
		}
		e.configBackups[path] = backup
		if err = replaceConfig(path, updated); err != nil {
			return err
		}
		if name == "node.yaml" {
			e.output = T(e.o.Lang, "Run pair-import on this Worker with its original pairing bundle, then pair-bind the fresh receipt on the upgraded controller.", "在本节点使用原配对包执行 pair-import，再在已升级的控制面使用新回执执行 pair-bind。")
		}
	}
	return nil
}

// SQLite's backup API includes committed WAL pages and atomically publishes a
// restored database through its pager, preserving the destination's ownership.
const sqliteBackup = `
from pathlib import Path
import sqlite3, sys
source, dest = (Path(p).resolve().as_uri() for p in sys.argv[1:3])
with sqlite3.connect(source+"?mode=ro", uri=True) as src, sqlite3.connect(dest+"?mode="+sys.argv[3], uri=True) as dst:
    src.backup(dst)
`

func (e *engine) backupDatabase(path, name string) error {
	copy := filepath.Join(e.stage, "old", name)
	if err := e.run("python3", "-c", sqliteBackup, path, copy, "rwc"); err != nil {
		return err
	}
	e.databases = append(e.databases, dbBackup{path, copy})
	return nil
}

type dbBackup struct{ path, copy string }

func (e *engine) workerUpgrade(tool, bundle string, check bool) error {
	args := []string{"upgrade-stopped-bundle", "--state-dir", filepath.Join(e.o.Data, "worker"),
		"--serve-id", e.upgradeServe, "--previous", e.previous.Digest, "--bundle-dir", bundle}
	if check {
		args = append(args, "--check")
	}
	return e.run(tool, args...)
}

func (e *engine) platformUpgrade(tool string, drain bool) error {
	args := []string{"-config", e.o.Etc + "/platform.yaml", "-upgrade-runtime-instance", e.upgradeServe, "-previous-bundle", e.previous.Digest}
	if drain {
		args = append(args, "-drain-upgrade-slots")
	}
	return e.run(tool, args...)
}

// Stop admission first. Old Serve and broker must still be available to retire
// private executions and to reject an upgrade with any remaining live work.
func (e *engine) prepareBundleUpgrade() error {
	var err error
	if e.previous, err = manifestIdentity(e.o.Install + "/runtime"); err != nil {
		return err
	}
	if e.next, err = manifestIdentity(e.stage + "/new/runtime"); err != nil {
		return err
	}
	if e.previous == e.next {
		// Verify installed bytes before preserving running services.
		if err := e.run("diff", "-qr", "--no-dereference", e.o.Install+"/runtime", e.stage+"/new/runtime"); err != nil {
			return fmt.Errorf("installed runtime differs from the staged bundle with the same identity: %w", err)
		}
		e.keepRuntime = true
		return nil
	}
	if !slices.Contains(e.active, "deepfork-serve.service") || !slices.Contains(e.active, "deepfork-resourced.service") {
		return errors.New("start the installed Worker and Serve to verify their identity before changing bundles")
	}
	if HasConsole(e.h.Role) && !slices.Contains(e.active, "deepfork-platformd.service") {
		return errors.New("start platformd before upgrading its runtime bundle so the controller can be verified")
	}
	if err = e.handshakeUsing(e.stage + "/new/lib/selfhost_helper.py"); err != nil {
		return err
	}
	if e.identity.Digest != e.previous.Digest || e.identity.Reader != e.previous.Contracts.Reader {
		return errors.New("running Serve differs from installed manifest")
	}
	e.upgradeServe = e.identity.Serve
	for _, unit := range []string{"deepfork-platformd.service", "deepfork-node.service"} {
		if slices.Contains(e.active, unit) {
			if err = e.system("stop", unit); err != nil {
				return err
			}
		}
	}
	if HasConsole(e.h.Role) {
		cfg, err := config.Load(e.o.Etc + "/platform.yaml")
		if err != nil {
			return err
		}
		var pinned bool
		for _, r := range cfg.Runtime.Custom {
			if r.InstanceID == e.upgradeServe && r.Manifest == e.o.Install+"/runtime/runtime-bundle.json" && r.Bundle == e.previous.Digest {
				pinned = true
			}
		}
		if !pinned {
			return errors.New("active Serve differs from the installed local platform route")
		}
		if err = e.platformUpgrade(e.stage+"/new/bin/platformd", true); err != nil {
			return err
		}
		if err = e.backupDatabase(cfg.Database.Path, "platform.db"); err != nil {
			return err
		}
	}
	return e.workerUpgrade(e.stage+"/new/runtime/smolvm-resourced", e.stage+"/new/runtime", true)
}

func (e *engine) beginUpgradeHealth() error {
	gate := e.o.Etc + "/platform.yaml.upgrade-pending"
	if err := writeFile(gate, "verifying runtime upgrade\n", 0644); err != nil {
		return err
	}
	e.healthGate = gate
	return nil
}

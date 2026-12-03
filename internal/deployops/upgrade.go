package deployops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"gopkg.in/yaml.v3"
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
	if previous == next {
		return nil, nil
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	runtime, _ := cfg["runtime"].(map[string]any)
	changed := false
	for _, group := range []any{runtime["custom"], cfg["routes"]} {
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
			e.output = "sudo deepfork-deploy pair · " + T(e.o.Lang, "renew the controller's remote runtime pins", "更新控制面登记的远端运行时标识")
		}
	}
	return nil
}

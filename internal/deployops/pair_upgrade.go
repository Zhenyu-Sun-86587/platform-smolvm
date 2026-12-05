package deployops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/runtime/customsmolvm"
)

type pairReceipt struct {
	Worker     string      `json:"worker_id"`
	Endpoint   string      `json:"endpoint"`
	Pin        string      `json:"node_spki_pin"`
	Generation uint64      `json:"enrollment_generation"`
	Manifest   string      `json:"manifest_json"`
	Routes     []pairRoute `json:"routes"`
}

type pairRoute struct {
	Instance string `json:"runtime_instance_id"`
	Local    string `json:"local_instance_id"`
	Bundle   string `json:"bundle_digest"`
	Reader   string `json:"state_reader_id"`
}

// Renewal keeps the controller's enrollment, credentials, operator settings and
// verified artifact placements. Only its existing route can consume the receipt.
func (e *engine) renewPair(raw []byte, receipt pairReceipt) (bool, error) {
	path := filepath.Join(e.o.Etc, "platform.yaml")
	cfg, err := config.Load(path)
	if err != nil {
		return false, err
	}
	for _, n := range cfg.Nodes {
		if n.ID != receipt.Worker {
			continue
		}
		for _, old := range n.Routes {
			for _, next := range receipt.Routes {
				if old.RuntimeInstanceID != next.Instance || old.BundleDigest == next.Bundle {
					continue
				}
				if len(receipt.Routes) != 1 || n.Endpoint != receipt.Endpoint || n.Pin != receipt.Pin || n.Generation != receipt.Generation || old.LocalInstanceID != next.Local {
					return true, errors.New("bundle renewal requires the existing pairing bundle, endpoint, Serve ID and enrollment key")
				}
				return true, e.applyPairUpgrade(path, raw, cfg.Database.Path, receipt, old, next)
			}
		}
	}
	return false, nil
}

func (e *engine) applyPairUpgrade(path string, raw []byte, databasePath string, receipt pairReceipt, old config.NodeRoute, next pairRoute) error {
	installed := customsmolvm.Route{Manifest: old.Manifest, Bundle: old.BundleDigest, Reader: old.Reader}
	previous, err := installed.LoadManifest()
	if err != nil {
		return err
	}
	if err := (customsmolvm.Route{Bundle: next.Bundle, Reader: next.Reader}).VerifyManifest([]byte(receipt.Manifest)); err != nil {
		return err
	}
	e.previous.Digest, e.previous.Contracts.Reader = old.BundleDigest, old.Reader
	e.next.Digest, e.next.Contracts.Reader = next.Bundle, next.Reader
	updated, err := refreshPins(raw, old.Manifest, e.previous, e.next, receipt.Worker)
	if err != nil {
		return err
	}
	if updated == nil {
		return errors.New("paired route is missing from installed config")
	}
	e.stage, err = os.MkdirTemp(e.o.Install, ".pair-renewal-")
	if err != nil {
		return err
	}
	if err = os.Mkdir(e.stage+"/old", 0700); err != nil {
		return err
	}
	e.configBackups = map[string]string{path: e.stage + "/old/platform.yaml", old.Manifest: e.stage + "/old/manifest.json"}
	if err = os.WriteFile(e.configBackups[path], raw, 0600); err != nil {
		return err
	}
	if err = os.WriteFile(e.configBackups[old.Manifest], previous, 0600); err != nil {
		return err
	}
	catalog := filepath.Join(e.o.Etc, "templates.json")
	stagedConfig := filepath.Join(e.stage, "platform.yaml")
	stagedCatalog := filepath.Join(e.stage, "templates.json")
	if err = os.WriteFile(stagedConfig, updated, 0600); err != nil {
		return err
	}
	if _, err = e.helper("pair-images", "--config", stagedConfig, "--receipt", e.o.Receipt, "--catalog", catalog, "--catalog-out", stagedCatalog); err != nil {
		return err
	}
	if updated, err = os.ReadFile(stagedConfig); err != nil {
		return err
	}
	catalogData, err := os.ReadFile(stagedCatalog)
	if err != nil {
		return err
	}
	unit := "deepfork-platformd.service"
	if err = e.system("is-active", "--quiet", unit); err != nil {
		return fmt.Errorf("start controller before renewal: %w", err)
	}
	e.active = []string{unit}
	e.switched = true
	if err = e.system("stop", unit); err != nil {
		return err
	}
	e.servicesStopped = true
	if err = e.backupDatabase(databasePath, "platform.db"); err != nil {
		return err
	}
	if err = replaceConfig(old.Manifest, []byte(receipt.Manifest)); err != nil {
		return err
	}
	if err = replaceConfig(path, updated); err != nil {
		return err
	}
	if err = e.changeUpgradeConfig(catalog, catalogData); err != nil {
		return err
	}
	e.upgradeServe = next.Instance
	if err = e.platformUpgrade(e.o.Install+"/bin/platformd", false); err != nil {
		return err
	}
	if err = e.beginUpgradeHealth(); err != nil {
		return err
	}
	if err = e.startActive(); err != nil {
		return err
	}
	if err = e.login("--wait-worker", receipt.Worker); err != nil {
		return err
	}
	if err = os.Remove(e.healthGate); err != nil {
		return err
	}
	e.switched = false
	return nil
}

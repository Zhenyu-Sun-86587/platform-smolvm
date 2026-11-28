package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
)

var errManagedSSHOrigin = errors.New("SSH Include belongs to a different Platform origin; run sandboxctl ssh-config sync --install")

func managedSSHOriginPin(origin string) string {
	digest := sha256.Sum256([]byte(origin))
	return hex.EncodeToString(digest[:])
}

func (state installedSSH) matchesOrigin(origin string) bool {
	return state.OriginPin == "" || state.OriginPin == managedSSHOriginPin(origin)
}

func (c *client) pinnedManagedSSHClient(expectedOrigin string) (*client, error) {
	pinned, err := c.pinnedClient()
	if err != nil {
		return nil, err
	}
	if expectedOrigin == "" {
		// Includes generated before the origin flag use the local installation record.
		dir, err := c.localDirectory()
		if err != nil {
			return nil, err
		}
		state, err := readInstalledSSH(filepath.Join(dir, "installed-ssh.json"))
		if err != nil {
			return nil, err
		}
		if state.Profile == c.profileName {
			expectedOrigin = state.OriginPin
		}
	}
	if expectedOrigin != "" && expectedOrigin != managedSSHOriginPin(pinned.origin) {
		return nil, errManagedSSHOrigin
	}
	return pinned, nil
}

func (c *client) protectLegacySSHInstall(ctx context.Context) error {
	dir, err := c.localDirectory()
	if err != nil {
		return err
	}
	marker := filepath.Join(dir, "installed-ssh.json")
	state, err := readInstalledSSH(marker)
	if err != nil || state.Profile != c.profileName || state.OriginPin != "" {
		return err
	}
	lock, err := sshFileLock(ctx, filepath.Join(dir, ".ssh-config.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err = readInstalledSSH(marker)
	if err != nil || state.Profile != c.profileName || state.OriginPin != "" {
		return err
	}
	// A logged-out profile supplies no previous origin for a legacy Include.
	// Keep that Include inactive until the user explicitly installs it again.
	state.OriginPin = "unbound"
	return writeInstalledSSH(marker, state)
}

func writeInstalledSSH(marker string, state installedSSH) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writePrivate(marker, raw)
}

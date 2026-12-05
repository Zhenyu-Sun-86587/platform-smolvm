package deployops

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Worker shutdown keeps these bind mounts for restart recovery. Purge releases
// them after the services have stopped and before removing their catalog.
func unmountWorkerNetworkPins(dataDir string) error {
	root, err := filepath.EvalSymlinks(dataDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	pins := filepath.Join(root, "worker", "network-namespaces")
	resolved, err := filepath.EvalSymlinks(pins)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if resolved != pins {
		return fmt.Errorf("Worker network namespace directory redirects to %s", resolved)
	}
	entries, err := os.ReadDir(pins)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), "router-") {
			continue
		}
		path := filepath.Join(pins, entry.Name())
		var stat unix.Stat_t
		if err := unix.Lstat(path, &stat); err != nil {
			return fmt.Errorf("inspect Worker network namespace %s: %w", path, err)
		}
		if entry.Name() != fmt.Sprintf("router-%d-%d", stat.Dev, stat.Ino) {
			continue
		}
		var fs unix.Statfs_t
		if err := unix.Statfs(path, &fs); err != nil {
			return fmt.Errorf("inspect Worker network namespace mount %s: %w", path, err)
		}
		if fs.Type == unix.NSFS_MAGIC {
			if err := unix.Unmount(path, 0); err != nil {
				return fmt.Errorf("unmount Worker network namespace %s: %w", path, err)
			}
		}
	}
	return nil
}

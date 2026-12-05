package deployops

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const composioInstall = "current/composio"

var composioFiles = []string{
	"bin/node", "worker.mjs", "connections.mjs", "catalogue.mjs",
	"package.json", "package-lock.json", "node_modules/@composio/core/package.json",
}

func (e *engine) installComposio() error {
	dest := filepath.Join(e.o.Install, composioInstall)
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	if err := os.Chmod(parent, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".composio-")
	if err != nil {
		return err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			os.RemoveAll(stage)
		}
	}()
	tree := filepath.Join(stage, "new")
	if err := e.extractComposio(tree); err != nil {
		return err
	}
	// A resumed fresh installation may already have installed this component.
	previous := filepath.Join(stage, "previous")
	err = os.Rename(dest, previous)
	hadPrevious := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	err = os.Rename(tree, dest)
	if err != nil && hadPrevious {
		restoreErr := os.Rename(previous, dest)
		keepStage = restoreErr != nil
		return errors.Join(err, restoreErr)
	}
	return err
}

func (e *engine) extractComposio(tree string) error {
	copyEntry := func(name string, content io.Reader) error {
		if !slices.Contains(composioFiles, name) && !strings.HasPrefix(name, "node_modules/") {
			return fmt.Errorf("unexpected Composio release member %q", name)
		}
		path := filepath.Join(tree, name)
		if exists(path) {
			return fmt.Errorf("duplicate Composio release member %q", name)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		mode := os.FileMode(0644)
		if name == "bin/node" {
			mode = 0755
		}
		return replaceFile(path, mode, content)
	}
	source := filepath.Join(e.art, composioArchive)
	err := e.readWithProgress(source, T(e.o.Lang, "Extracting Composio…", "正在解压 Composio…"), func(r io.Reader) error {
		return readReleaseTar(r, func(name string, h *tar.Header, content io.Reader) error {
			if h.Typeflag == tar.TypeDir {
				return nil
			}
			return copyEntry(name, content)
		})
	})
	if err != nil {
		return err
	}
	for _, name := range composioFiles {
		if info, err := os.Stat(filepath.Join(tree, name)); err != nil || info.Size() == 0 {
			return fmt.Errorf("missing or empty Composio release member %q", name)
		}
	}
	return filepath.WalkDir(tree, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return os.Chmod(path, 0755)
	})
}

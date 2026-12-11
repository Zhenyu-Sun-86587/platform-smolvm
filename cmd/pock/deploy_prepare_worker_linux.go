//go:build linux && cgo

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/runtime/workerclient"
)

func deployPrepareWorkerCommand() *cobra.Command {
	return &cobra.Command{Use: "prepare-worker DATA BUNDLE", Hidden: true, Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Geteuid() != 0 {
				return errors.New("managed Worker startup requires root")
			}
			data, bundle := args[0], args[1]
			for _, dir := range args {
				if dir == "/" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
					return errors.New("managed Worker startup requires canonical absolute paths")
				}
			}
			digest := "sha256:" + filepath.Base(bundle)
			if !nodeproto.ValidDigest(digest) {
				return errors.New("managed Worker startup requires its exact retained Bundle path")
			}
			instance, err := managedServeInstance(data)
			if err != nil {
				return err
			}
			if err := prepareManagedVMMDirectories("/run", instance); err != nil {
				return err
			}
			client := workerclient.Client{Socket: filepath.Join(data, "worker.sock"), Bundle: digest}
			if err := recoverStartingWorker(cmd.Context(), client); err != nil {
				var fault *workerclient.Fault
				if !errors.As(err, &fault) || fault.Code != "E_RECOVERING" {
					return err
				}
				// Serve must remain available to reconcile unresolved executions.
				_, err = fmt.Fprintln(cmd.ErrOrStderr(), "Worker recovery is pending:", fault.Message)
				return err
			}
			return nil
		},
	}
}

func managedServeInstance(data string) (string, error) {
	state := filepath.Join(data, "serve")
	marker := filepath.Join(state, ".smolvm-deep-state-v1")
	file, err := os.OpenFile(marker, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("initialize the private Serve state directory before applying the Node route: %w", err)
	}
	defer file.Close()
	var metadata unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &metadata); err != nil {
		return "", err
	}
	if metadata.Mode&unix.S_IFMT != unix.S_IFREG || metadata.Uid != 0 || metadata.Nlink != 1 ||
		metadata.Mode&0o022 != 0 || metadata.Size > 128 {
		return "", errors.New("invalid managed Serve state marker")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 129))
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(state))
	instance, prefix := strings.CutPrefix(string(raw), fmt.Sprintf("smolvm-deep-state/1\n%x\n", hash[:16]))
	instance, suffix := strings.CutSuffix(instance, "\n")
	identity, err := hex.DecodeString(instance)
	if !prefix || !suffix || err != nil || len(identity) != 16 || hex.EncodeToString(identity) != instance {
		return "", errors.New("invalid identity in the managed Serve state marker")
	}
	return instance, nil
}

func prepareManagedVMMDirectories(runtimeRoot, instance string) error {
	base := filepath.Join(runtimeRoot, "smolvm-custom")
	managed := filepath.Join(base, "managed")
	for _, dir := range []struct {
		path string
		mode uint32
	}{{base, 0o755}, {managed, 0o711}, {filepath.Join(managed, instance), 0o711}} {
		if err := prepareManagedVMMSocketDirectory(dir.path, dir.mode); err != nil {
			return fmt.Errorf("prepare managed VMM socket directory %s: %w", dir.path, err)
		}
	}
	return nil
}

func prepareManagedVMMSocketDirectory(path string, mode uint32) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var metadata unix.Stat_t
	if err := unix.Fstat(fd, &metadata); err != nil {
		return err
	}
	if metadata.Uid != 0 || metadata.Gid != 0 || metadata.Mode&0o022 != 0 {
		return errors.New("directory must be root-owned and protected from writes by other users")
	}
	return unix.Fchmod(fd, mode)
}

func recoverStartingWorker(ctx context.Context, client workerclient.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := client.RecoverCatalog(ctx)
		if !errors.Is(err, unix.ECONNREFUSED) && !errors.Is(err, unix.ENOENT) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for managed Worker socket: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

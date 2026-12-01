package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const managedSSHKeyHeader = "X-Sandbox-SSH-Public-Key"

func managedSSHIdentity(dir string) string {
	return filepath.Join(dir, "ssh-ed25519")
}

func ensureManagedSSHIdentity(ctx context.Context, dir string) (string, error) {
	lock, err := lockPrivateDirectory(ctx, dir, ".credentials.lock")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	path := managedSSHIdentity(dir)
	if _, err := managedSSHPublicKey(path); !errors.Is(err, os.ErrNotExist) {
		return path, err
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(private, "sandboxctl-managed")
	if err != nil {
		return "", err
	}
	return path, writePrivate(path, pem.EncodeToMemory(block))
}

func managedSSHPublicKey(path string) (string, error) {
	raw, err := readPrivate(path, 16<<10)
	if err != nil {
		return "", err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	clear(raw)
	if err != nil || signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return "", errors.New("saved managed SSH key is not an unencrypted Ed25519 key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

func lockPrivateDirectory(ctx context.Context, dir, lock string) (*os.File, error) {
	if err := ensurePrivateDirectory(dir); err != nil {
		return nil, err
	}
	return sshFileLock(ctx, filepath.Join(dir, lock))
}

func (c *client) lockProfile(ctx context.Context, name string) (*os.File, error) {
	dir, err := c.profileDirectory()
	if err != nil {
		return nil, err
	}
	return lockPrivateDirectory(ctx, dir, name)
}

func sshFileLock(ctx context.Context, path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			if daemonDelay(ctx, 100*time.Millisecond) {
				continue
			}
			err = ctx.Err()
		}
		file.Close()
		return nil, err
	}
}

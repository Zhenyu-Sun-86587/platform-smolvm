//go:build linux && cgo

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"sandbox-platform/internal/deploy"
)

// The helper is streamed from the pinned release. The same fixed bootstrap
// accepts a fresh server or one with an earlier version of sandboxctl.
const deploySSHBootstrap = `set -eu
umask 077
helper=$(mktemp /tmp/sandbox-deploy.XXXXXXXX)
trap 'rm -f -- "$helper"' EXIT
trap 'exit 1' HUP INT TERM
head -c "$1" >"$helper"
printf '%s  %s\n' "$2" "$helper" | sha256sum --strict --status -c
chmod 0700 "$helper"
"$helper" deploy target-session
`

type deployBootstrap struct {
	root string
	raw  []byte
	hash string
}

func newDeployBootstrap(root string, manifest deploy.ReleaseManifest) (deployBootstrap, error) {
	const member = "bin/sandboxctl"
	i := slices.IndexFunc(manifest.Files, func(f deploy.ReleaseFile) bool { return f.Path == member })
	if i < 0 {
		return deployBootstrap{}, errors.New("release does not contain the SSH installer helper")
	}
	raw, err := os.ReadFile(filepath.Join(root, member))
	if err != nil {
		return deployBootstrap{}, err
	}
	hash := manifest.Files[i].SHA256
	if releaseSHA256(raw) != hash {
		return deployBootstrap{}, errors.New("SSH installer helper differs from the verified release")
	}
	return deployBootstrap{root: root, raw: raw, hash: hash}, nil
}

type deploySession struct {
	command *exec.Cmd
	in      io.WriteCloser
	out     *bufio.Reader
	stderr  *bytes.Buffer
	target  string
	waited  bool
}

func (b deployBootstrap) open(ctx context.Context, t deploy.Target, request roleRequest) (*deploySession, error) {
	h := t.SSH
	if h.KnownHostsFile == "" {
		return nil, fmt.Errorf("target %s requires a known_hosts_file for managed apply", t.ID)
	}
	args := []string{
		"-F", "/dev/null", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + strconv.Quote(strings.ReplaceAll(h.KnownHostsFile, "%", "%%")),
		"-o", "UpdateHostKeys=no", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes",
		"-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3", "-p", strconv.Itoa(h.Port), "-l", h.User,
	}
	if h.IdentityFile != "" {
		args = append(args, "-i", h.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	remote := "/bin/sh -c " + deployShellWord(deploySSHBootstrap) + " sandbox-deploy " + strconv.Itoa(len(b.raw)) + " " + b.hash
	if h.User != "root" {
		remote = "sudo -n -- " + remote
	}
	args = append(args, "--", h.Host, remote)
	command := exec.CommandContext(ctx, "ssh", args...)
	session := &deploySession{command: command, stderr: new(bytes.Buffer), target: t.ID}
	command.Stderr = session.stderr
	var err error
	session.in, err = command.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := command.StdoutPipe()
	if err != nil {
		session.in.Close()
		return nil, err
	}
	session.out = bufio.NewReader(out)
	if err := command.Start(); err != nil {
		session.in.Close()
		return nil, err
	}
	if _, err := session.in.Write(b.raw); err != nil {
		return nil, session.issue("transfer the SSH installer helper", err)
	}
	if err := writeRoleRequest(session.in, request); err != nil {
		return nil, session.issue("send role request", err)
	}
	return session, nil
}

func deployShellWord(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (s *deploySession) close() error {
	if s.waited {
		return nil
	}
	s.waited = true
	_ = s.in.Close()
	return s.command.Wait()
}

func (s *deploySession) issue(op string, cause error) error {
	err := s.close()
	var message string
	if detail := strings.TrimSpace(s.stderr.String()); detail != "" {
		message = ": " + detail
	}
	return fmt.Errorf("target %s: %s: %w%s", s.target, op, errors.Join(cause, err), message)
}

func (b deployBootstrap) call(ctx context.Context, req roleRequest, reply *roleReply) error {
	s, err := b.open(ctx, req.Target, req)
	if err != nil {
		return err
	}
	defer s.close()
	if req.Upload {
		// The file list is part of the request. The receiver reads exactly the
		// approved size and hashes each file before publishing the revision.
		for _, member := range req.Files {
			f, err := os.Open(filepath.Join(b.root, member.Path))
			if err != nil {
				return s.issue("read release member "+member.Path, err)
			}
			_, err = io.CopyN(s.in, f, member.Size)
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				return s.issue("transfer release member "+member.Path, errors.Join(err, closeErr))
			}
		}
	}
	_ = s.in.Close()
	*reply = roleReply{}
	if err := json.NewDecoder(s.out).Decode(reply); err != nil {
		return s.issue(req.Op, err)
	}
	if err := s.close(); err != nil {
		return s.issue(req.Op, err)
	}
	return nil
}

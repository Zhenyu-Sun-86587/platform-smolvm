package guesttools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	claudeassets "sandbox-platform/guest/templates/agent-session-claude"
	guestidentity "sandbox-platform/guest/templates/guest-identity"
	"sandbox-platform/internal/buildinfo"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

//go:embed install.sh
var install string

var installRelease = install + "\n" + guestidentity.LinkSkill + `
mv -fT -- "$receipt_tmp" "$skill/release-sha256"
`

var prepareRelease = `
skill=/usr/local/share/sandbox-platform/skills/sandboxctl-guest
if [ -x /usr/local/bin/sandboxctl ] && [ -x /usr/local/bin/pock ] && [ -r "$skill/SKILL.md" ] &&
   [ -r "$skill/../sandboxctl-automation/SKILL.md" ] && [ -r "$skill/../sandboxctl-desktop/SKILL.md" ] &&
   [ -x /usr/local/sbin/sandboxctl-install-agent ] &&
   [ -x /usr/local/share/sandbox-platform/agent-tools/clipboard/xclip ] &&
   [ -r /etc/profile.d/sandbox-device-clipboard.sh ] &&
   { [ "$2" = false ] || [ -x /usr/local/bin/sandbox-agent-session ]; }; then
    if [ "$(head -c 65 "$skill/release-sha256" 2>/dev/null || :)" = "$1" ]; then
        printf 'current\n'
        exit 0
    fi
    if printf '%s' "$3" | sha256sum --check --status 2>/dev/null; then
        receipt_tmp=$(mktemp "$skill/.release.XXXXXXXX")
        trap 'rm -f -- "$receipt_tmp"' EXIT
        printf '%s\n' "$1" >"$receipt_tmp"
        chmod 0644 "$receipt_tmp"
` + guestidentity.LinkSkill + `
        mv -fT -- "$receipt_tmp" "$skill/release-sha256"
        printf 'current\n'
        exit 0
    fi
fi
mktemp -d /var/tmp/.sandboxctl-release.XXXXXXXX
`

var checksum = regexp.MustCompile(`^[0-9a-f]{64}$`)
var stagingDirectory = regexp.MustCompile(`^/var/tmp/\.sandboxctl-release\.[A-Za-z0-9]{8}$`)

type Release struct {
	payload           []byte // Compressed once for all managed guests on this server.
	payloadSHA        string
	digest            string
	installedManifest string
	adapter           bool
}

// LoadInstalled loads the release CLI only when its installer supplied a receipt.
func LoadInstalled(platformd string) (*Release, error) {
	dir := filepath.Dir(platformd)
	cli, err := readReleaseBinary(dir, "sandboxctl", buildinfo.GuestClientChecksumFile)
	if err != nil || cli == nil {
		return nil, err
	}
	adapter, err := readReleaseBinary(dir, "sandbox-agent-session", buildinfo.GuestAdapterChecksumFile)
	if err != nil {
		return nil, err
	}
	return load(cli, adapter)
}

func readReleaseBinary(dir, name, receiptFile string) ([]byte, error) {
	receipt, err := os.ReadFile(filepath.Join(dir, receiptFile))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(receipt) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	expected := strings.TrimSpace(string(receipt))
	if !checksum.MatchString(expected) {
		return nil, fmt.Errorf("invalid installed guest %s checksum", name)
	}
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	binary, err := io.ReadAll(io.LimitReader(file, guestfiles.MaxUpload+1))
	if err != nil {
		return nil, err
	}
	if len(binary) == 0 || len(binary) > guestfiles.MaxUpload {
		return nil, fmt.Errorf("installed guest %s exceeds file transfer limits or is empty", name)
	}
	if fmt.Sprintf("%x", sha256.Sum256(binary)) != expected {
		return nil, fmt.Errorf("installed guest %s SHA-256 differs from the release receipt", name)
	}
	return binary, nil
}

func load(cli, adapter []byte) (*Release, error) {
	type payloadFile struct {
		name, installed string
		mode            int64
		data            []byte
	}
	const skills = "/usr/local/share/sandbox-platform/skills/"
	const support = "/usr/local/share/sandbox-platform/agent-tools/"
	files := []payloadFile{
		{"sandboxctl", "/usr/local/bin/sandboxctl", 0755, cli},
		{"SKILL.md", skills + "sandboxctl-guest/SKILL.md", 0644, []byte(guestidentity.Skill)},
		{"automation-SKILL.md", skills + "sandboxctl-automation/SKILL.md", 0644, []byte(guestidentity.AutomationSkill)},
		{"desktop-SKILL.md", skills + "sandboxctl-desktop/SKILL.md", 0644, []byte(guestidentity.DesktopSkill)},
		{"sandboxctl-install-agent", "/usr/local/sbin/sandboxctl-install-agent", 0755, guestidentity.InstallAgent},
		{"clipboard-xclip", support + "clipboard/xclip", 0755, guestidentity.ClipboardXClip},
		{"clipboard-profile.sh", "/etc/profile.d/sandbox-device-clipboard.sh", 0644, guestidentity.ClipboardProfile},
	}
	if adapter != nil {
		files = append(files, payloadFile{"sandbox-agent-session", "/usr/local/bin/sandbox-agent-session", 0755, adapter})
	}
	for _, name := range []string{"bridge.mjs", "package.json", "package-lock.json"} {
		data, err := claudeassets.Files.ReadFile(name)
		if err != nil {
			return nil, err
		}
		files = append(files, payloadFile{"claude/" + name, support + "claude/" + name, 0644, data})
	}
	var payload bytes.Buffer
	var installedManifest strings.Builder
	compressed, err := gzip.NewWriterLevel(&payload, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	archive := tar.NewWriter(compressed)
	for _, f := range files {
		if err := archive.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			return nil, err
		}
		if _, err := archive.Write(f.data); err != nil {
			return nil, err
		}
		fmt.Fprintf(&installedManifest, "%x  %s\n", sha256.Sum256(f.data), f.installed)
	}
	if err = errors.Join(archive.Close(), compressed.Close()); err != nil {
		return nil, err
	}
	if payload.Len() > guestfiles.MaxUpload {
		return nil, errors.New("guest CLI release payload exceeds file transfer limits")
	}
	payloadSHA := fmt.Sprintf("%x", sha256.Sum256(payload.Bytes()))
	digest := sha256.Sum256([]byte(payloadSHA + "\x00" + installRelease))
	return &Release{payload: payload.Bytes(), payloadSHA: payloadSHA, digest: fmt.Sprintf("%x", digest),
		installedManifest: installedManifest.String(), adapter: adapter != nil}, nil
}

func (r *Release) Digest() string { return r.digest }

// Install uses the same exact-execution Guest Agent stream as file uploads.
// A matching on-disk receipt or the exact installed files avoid a transfer.
func (r *Release) Install(ctx context.Context, adapter rt.Adapter, binding registry.Binding, authorize func(context.Context) error) error {
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	ref := binding.ExecutionRef()
	if err := authorize(ctx); err != nil {
		return err
	}
	result, err := guest.GuestExec(ctx, ref, rt.ExecRequest{Cwd: "/", Command: []string{
		"/bin/sh", "-eu", "-c", prepareRelease, "sandboxctl-prepare", r.digest, strconv.FormatBool(r.adapter), r.installedManifest,
	}})
	if err != nil {
		return err
	}
	status := strings.TrimSpace(string(result.Stdout))
	if result.ExitCode == 0 && status == "current" {
		return nil
	}
	if result.ExitCode != 0 || !stagingDirectory.MatchString(status) {
		return errors.New("could not create a private staging directory for the guest CLI")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = guest.GuestExec(cleanup, ref, rt.ExecRequest{Cwd: "/", Command: []string{"/bin/rm", "-rf", "--", status}, TimeoutSeconds: 3})
	}()
	session, err := guestfiles.Open(ctx, adapter, binding, authorize)
	if err != nil {
		return err
	}
	err = session.Upload(status+"/guest-tools.tar.gz", bytes.NewReader(r.payload), int64(len(r.payload)))
	_ = session.Close()
	if err != nil {
		return fmt.Errorf("transfer guest sandboxctl: %w", err)
	}
	if err := authorize(ctx); err != nil {
		return err
	}
	result, err = guest.GuestExec(ctx, ref, rt.ExecRequest{Cwd: "/", Command: []string{
		"/bin/sh", "-eu", "-c", installRelease, "sandboxctl-install", status, r.payloadSHA, r.digest,
	}, TimeoutSeconds: 30})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("guest sandboxctl installation exited with status %d", result.ExitCode)
	}
	return nil
}

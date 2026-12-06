package lifecycle

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

type sshPublicIdentity struct {
	meta os.FileInfo
	key  string
}

func (e *Engine) sshHostKeyPath(mid string) string {
	return filepath.Join(e.Config.StateDir, "secrets", "ssh", mid)
}

func (e *Engine) SSHHostPublicKey(mid string) (string, error) {
	path := e.sshHostKeyPath(mid)
	if cached, ok := e.sshPublicKeys.Load(mid); ok {
		identity := cached.(sshPublicIdentity)
		if current, err := os.Stat(path); err == nil && os.SameFile(identity.meta, current) &&
			identity.meta.Size() == current.Size() && identity.meta.ModTime().Equal(current.ModTime()) &&
			identity.meta.Mode() == current.Mode() {
			return identity.key, nil
		}
	}
	private, public, err := e.SSHHostKey(mid)
	clear(private)
	return strings.TrimSpace(string(public)), err
}

// The logical machine retains its key across fenced execution replacements.
func (e *Engine) SSHHostKey(mid string) ([]byte, []byte, error) {
	path := e.sshHostKeyPath(mid)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if err = provisionSSHHostKey(path, mid); err != nil {
			return nil, nil, err
		}
		file, err = os.Open(path)
	}
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, 64<<10))
	if err != nil {
		clear(raw)
		return nil, nil, err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		clear(raw)
		return nil, nil, err
	}
	after, err := file.Stat()
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		clear(raw)
		return nil, nil, errors.Join(err, registry.ErrStaleObservation)
	}
	public := ssh.MarshalAuthorizedKey(signer.PublicKey())
	e.sshPublicKeys.Store(mid, sshPublicIdentity{after, strings.TrimSpace(string(public))})
	return raw, public, nil
}

func provisionSSHHostKey(path, name string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	defer clear(private)
	block, err := ssh.MarshalPrivateKey(private, name)
	if err != nil {
		return err
	}
	raw := pem.EncodeToMemory(block)
	defer clear(raw)
	file, err := os.CreateTemp(dir, ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
func (e *Engine) InstallSSH(ctx context.Context, b registry.Binding) (string, error) {
	adapter, err := e.ForBinding(b)
	if err != nil {
		return "", err
	}
	var guest rt.NativeGuestControl
	if b.RuntimeBundleID != "" {
		machine, err := e.DB.GetMachine(ctx, b.MachineID)
		if err != nil {
			return "", err
		}
		template, err := e.DB.GetTemplate(ctx, machine.TemplateID)
		if err != nil {
			return "", err
		}
		boot, err := templates.ReadSpec(template)
		if err != nil {
			return "", err
		}
		if boot.BootMode == rt.BootSystem {
			var ok bool
			guest, ok = adapter.(rt.NativeGuestControl)
			if !ok || !boot.ManagedSSH || b.ExecutionEpoch < 1 || b.IncarnationID == "" {
				return "", rt.ErrUnsupported
			}
		}
	}
	private, public, err := e.SSHHostKey(b.MachineID)
	if err != nil {
		return "", err
	}
	authorized, err := e.authorizedSSHKeys(ctx)
	if err != nil {
		return "", err
	}
	if guest != nil {
		return installSystemSSH(ctx, b.ExecutionRef(), guest, private, public, authorized)
	}
	mode := uint32(0600)
	for _, v := range []struct {
		name string
		data []byte
	}{{"/run/sandbox-taskd/host-key.new", private}, {"/run/sandbox-taskd/host-pub.new", public}, {"/run/sandbox-taskd/authorized-keys.new", authorized}} {
		if err = adapter.UploadFileWithOptions(ctx, b.RuntimeName, v.name, bytes.NewReader(v.data), rt.FileOptions{Size: int64(len(v.data)), Mode: &mode}); err != nil {
			return "", err
		}
	}
	// This fixed command only addresses paths within the selected guest. Never
	// interpolate supplied user keys or a host path into guest shell source.
	const install = `set -eu
 umask 077
 d=/run/sandbox-taskd
 svc=/usr/local/share/sandbox-managed/services/sshd
 install -d -m 0700 /root/.ssh
 install -m 0600 "$d/authorized-keys.new" /root/.ssh/authorized_keys
 if ! cmp -s "$d/host-key.new" /etc/ssh/sandbox_host_ed25519_key; then
   /usr/bin/sv -w 10 force-stop "$svc"
   install -m 0600 "$d/host-key.new" /etc/ssh/sandbox_host_ed25519_key
   install -m 0644 "$d/host-pub.new" /etc/ssh/sandbox_host_ed25519_key.pub
   sync -f /etc/ssh
   /usr/bin/sv -w 10 start "$svc"
 fi
 rm -f "$d/host-key.new" "$d/host-pub.new" "$d/authorized-keys.new"
 ssh-keygen -y -f /etc/ssh/sandbox_host_ed25519_key`
	res, err := adapter.Exec(ctx, b.RuntimeName, rt.ExecRequest{Command: []string{"/bin/sh", "-c", install}, TimeoutSeconds: 30})
	return verifySSHHostKey(res, public, err)
}

func (e *Engine) authorizedSSHKeys(ctx context.Context) ([]byte, error) {
	// Alias keys are scoped by the gateway at sign-in, not authorized on
	// every Guest through the older published SSH service's global key set.
	keys, err := e.DB.ReadDB().QueryContext(ctx, `SELECT public_material FROM credentials
		WHERE kind='ssh_public_key' AND revoked_at IS NULL
		AND COALESCE(json_extract(scope_json,'$.purpose'),'')!='aliases' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer keys.Close()
	var authorized bytes.Buffer
	for keys.Next() {
		var key string
		if err := keys.Scan(&key); err != nil {
			return nil, err
		}
		authorized.WriteString(strings.TrimSpace(key))
		authorized.WriteByte('\n')
	}
	return authorized.Bytes(), keys.Err()
}

func installSystemSSH(ctx context.Context, execution rt.ExecutionRef, guest rt.NativeGuestControl, private, public, authorized []byte) (string, error) {
	var input strings.Builder
	for _, data := range [][]byte{private, public, authorized} {
		input.WriteString(base64.StdEncoding.EncodeToString(data))
		input.WriteByte('\n')
	}
	res, err := guest.GuestExec(ctx, execution, rt.ExecRequest{
		Command: []string{systemSSHCommand, "--stdin"}, Stdin: input.String(), TimeoutSeconds: 30,
	})
	return verifySSHHostKey(res, public, err)
}

func verifySSHHostKey(res rt.ExecResult, public []byte, err error) (string, error) {
	if err != nil {
		return "", err
	}
	a, _, _, _, err := ssh.ParseAuthorizedKey(res.Stdout)
	if res.ExitCode != 0 || err != nil || !bytes.Equal(bytes.TrimSpace(public), bytes.TrimSpace(ssh.MarshalAuthorizedKey(a))) {
		return "", errors.New("guest SSH host key installation not verified")
	}
	return string(bytes.TrimSpace(public)), nil
}

type sshEvidence struct {
	Revision *int64 `json:"ssh_key_revision"`
	Ready    bool   `json:"ssh_ready"`
	Key      string `json:"ssh_host_key"`
}

func (e *Engine) SSHKeyRevision(ctx context.Context) (int64, error) {
	return e.DB.SSHKeyRevision(ctx)
}
func (e *Engine) refreshSSH(ctx context.Context, m registry.Machine, x *registry.Observation) {
	var prev sshEvidence
	_ = json.Unmarshal(m.CurrentBinding.GuestManagementEvidence, &prev)
	x.GuestManagementEvidence = JSON(map[string]any{"task_manager": x.GuestManagementEvidence, "ssh_key_revision": prev.Revision, "ssh_ready": prev.Ready, "ssh_host_key": prev.Key})
	version, err := e.SSHKeyRevision(ctx)
	if err != nil || (prev.Revision != nil && *prev.Revision == version && prev.Ready) {
		return
	}
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		return
	}
	var owner string
	if owner, err = e.DB.OwnerID(ctx); err != nil {
		return
	}
	// Installation is a managed Guest write and therefore owns the machine lock.
	key := fmt.Sprintf("ssh-%s-%d-%d", m.CurrentBinding.ID, version, time.Now().Unix()/60)
	_, _, _ = e.DB.Accept(ctx, registry.AcceptRequest{PrincipalID: owner, Epoch: ctl.ControlEpoch, Key: key, Scope: "POST /internal/ssh/" + m.ID, MachineID: m.ID, ExpectedGeneration: m.BindingGeneration, Kind: "sync_keys", Request: JSON(map[string]int64{"key_set_revision": version})})
}
func (j *Job) updateSSH(ctx context.Context) error {
	var r struct {
		Revision int64 `json:"key_set_revision"`
	}
	if err := json.Unmarshal(j.Op.Request, &r); err != nil {
		return err
	}
	o, err := j.loadOwned(ctx)
	if err != nil {
		return err
	}
	if o.State != "running" {
		return registry.ErrConflict
	}
	if err = j.Stage(ctx, "sync_keys", ""); err != nil {
		return err
	}
	key, err := j.InstallSSH(ctx, j.Binding)
	if err != nil {
		return err
	}
	x := Evidence(o)
	x.GuestManagementStatus = j.Binding.GuestManagementStatus
	x.GuestManagementEvidence = JSON(map[string]any{"ssh_ready": true, "ssh_key_revision": r.Revision, "ssh_host_key": key})
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Observation: &x})
}

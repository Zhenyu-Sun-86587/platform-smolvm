package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

const systemSSHCommand = "/usr/local/sbin/sandbox-system-ssh-sync"
const SystemSSHPort = 2222

type nativeSSHEvidence struct {
	Hostname         string                      `json:"hostname,omitempty"`
	Ready            bool                        `json:"ssh_ready"`
	Key              string                      `json:"ssh_host_key,omitempty"`
	KeysetDigest     string                      `json:"ssh_keyset_digest,omitempty"`
	Execution        rt.ExecutionRef             `json:"ssh_execution"`
	GuestToolsDigest string                      `json:"guest_tools_digest,omitempty"`
	FileTransfer     *rt.GuestFileEvidence       `json:"file_transfer,omitempty"`
	ExecStream       *rt.GuestExecStreamEvidence `json:"exec_stream,omitempty"`
}

type nativeSSHRequest struct {
	KeysetDigest string          `json:"key_set_digest"`
	Execution    rt.ExecutionRef `json:"execution"`
}

// GuestHostnameApplied reports whether this execution has finished provisioning
// the login account and applying the current machine display name.
func GuestHostnameApplied(b registry.Binding, name string) bool {
	var evidence nativeSSHEvidence
	return b.ExecutionEpoch > 0 && json.Unmarshal(b.GuestManagementEvidence, &evidence) == nil &&
		evidence.Execution == b.ExecutionRef() && evidence.Hostname == SanitizeGuestHostname(name)
}

func keysetDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func (e *Engine) systemGuestProfile(ctx context.Context, binding registry.Binding) (templates.Spec, string, string, error) {
	machine, err := e.DB.GetMachine(ctx, binding.MachineID)
	if err != nil {
		return templates.Spec{}, "", "", err
	}
	template, err := e.DB.GetTemplate(ctx, machine.TemplateID)
	if err != nil {
		return templates.Spec{}, "", "", err
	}
	spec, err := templates.ReadSpec(template)
	return spec, machine.Name, template.GuestRelease, err
}

func systemSSHEvidence(b registry.Binding) (nativeSSHEvidence, error) {
	var none nativeSSHEvidence
	if b.ExecutionEpoch == 0 || b.Status != "current" || len(b.GuestManagementEvidence) == 0 {
		return none, nil
	}
	var evidence nativeSSHEvidence
	if err := json.Unmarshal(b.GuestManagementEvidence, &evidence); err != nil {
		return none, err
	}
	if !evidence.Ready || evidence.Execution != b.ExecutionRef() {
		return none, nil
	}
	return evidence, nil
}

func (e *Engine) VerifiedNativeSSHKey(ctx context.Context, b registry.Binding, port uint16) (string, error) {
	if port != SystemSSHPort {
		return "", nil
	}
	evidence, err := systemSSHEvidence(b)
	if err != nil || evidence.Key == "" {
		return "", err
	}
	keys, err := e.authorizedSSHKeys(ctx)
	if err != nil || evidence.KeysetDigest != keysetDigest(keys) {
		return "", err
	}
	return evidence.Key, nil
}

// ObservedSystemSSHKey reports the listener identity for this execution.
func ObservedSystemSSHKey(b registry.Binding) (string, error) {
	evidence, err := systemSSHEvidence(b)
	return evidence.Key, err
}

func (e *Engine) observeSystemGuest(ctx context.Context, binding registry.Binding, adapter rt.Adapter, x *registry.Observation, timeout time.Duration) string {
	ref := x.Native.Execution
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok || ref.ExecutionEpoch == 0 || x.Native.PowerState != registry.PowerRunning ||
		ref != binding.ExecutionRef() && !x.Native.VerifiedLaunch && !x.Native.VerifiedRestore {
		return ""
	}
	profile, name, release, err := e.systemGuestProfile(ctx, binding)
	if err != nil || profile.BootMode != rt.BootSystem {
		return ""
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	x.GuestManagementStatus = "degraded"
	var evidence nativeSSHEvidence
	if json.Unmarshal(binding.GuestManagementEvidence, &evidence) != nil || evidence.Execution != ref {
		evidence = nativeSSHEvidence{Execution: ref}
	}
	needsHostname := name != "" && evidence.Hostname != SanitizeGuestHostname(name)
	var capabilities []string
	if inspection, ok := adapter.(interface {
		GuestCapabilities(context.Context, rt.ExecutionRef) ([]string, error)
	}); ok {
		capabilities, err = inspection.GuestCapabilities(probe, ref)
	} else if !needsHostname {
		// The scoped identity exec below also proves Guest Agent reachability.
		err = guest.GuestPing(probe, ref)
	}
	if err != nil {
		return ""
	}
	if needsHostname {
		var toolsReady, toolsDeadline <-chan struct{}
		if e.GuestTools != nil && release == rt.SystemBootProfile && ref == binding.ExecutionRef() && binding.PowerState == registry.PowerRunning {
			// Prepare the CLI alongside the initial hostname. The user command
			// entry points will require the result for this execution.
			install, stop := context.WithTimeout(ctx, guestToolsAdmissionTimeout)
			defer stop()
			done := make(chan struct{})
			toolsReady = done
			toolsDeadline = install.Done()
			go func() {
				defer close(done)
				_ = e.installGuestTools(install, binding)
			}()
		}
		evidence.Hostname = e.reconcileGuestHostname(probe, guest, binding, ref, name)
		if evidence.Hostname == "" {
			x.GuestManagementEvidence = JSON(nativeSSHEvidence{Execution: ref, GuestToolsDigest: evidence.GuestToolsDigest})
			return ""
		}
		if toolsReady != nil {
			select {
			case <-toolsReady:
			case <-toolsDeadline:
			}
		}
	}
	x.GuestManagementStatus = "ready"
	evidence.FileTransfer = nil
	evidence.ExecStream = nil
	if _, ok := PolicyClient(adapter, binding); ok && capabilities != nil {
		evidence.FileTransfer = &rt.GuestFileEvidence{Execution: ref, Supported: slices.Contains(capabilities, rt.SystemFileTransferCapability)}
		evidence.ExecStream = &rt.GuestExecStreamEvidence{Execution: ref, Supported: slices.Contains(capabilities, rt.SystemExecStreamCapability)}
	}
	x.GuestManagementEvidence = JSON(evidence)
	if !profile.ManagedSSH {
		return ""
	}
	var published bool
	err = e.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM services WHERE machine_id=? AND kind='ssh' AND guest_port=? AND enabled=1
	)`, binding.MachineID, SystemSSHPort).Scan(&published)
	if err != nil || !published {
		return ""
	}
	keys, err := e.authorizedSSHKeys(ctx)
	if err != nil {
		return ""
	}
	digest := keysetDigest(keys)
	if evidence.Ready && evidence.KeysetDigest == digest {
		return ""
	}
	evidence.Ready = false
	x.GuestManagementEvidence = JSON(evidence)
	return digest
}

// The publication of a running execution starts its first Guest handshake
// independently of HTTP readers. A replaced binding cannot accept the reply.
func (e *Engine) observePublishedGuest(ctx context.Context, machine, binding string, ref rt.ExecutionRef) {
	_ = e.DB.Until(ctx, machine, func() (bool, error) {
		m, err := e.DB.GetMachine(ctx, machine)
		b := m.CurrentBinding
		if err != nil || b == nil || b.PowerState != registry.PowerRunning ||
			binding != "" && b.ID != binding || ref.InstanceID != "" && b.ExecutionRef() != ref {
			return true, err
		}
		if m.ActiveOperationID != "" {
			return false, nil
		}
		adapter, err := e.ForBinding(*b)
		if err != nil {
			return true, err
		}
		x := nativeObservation(*b, b.ExecutionRef(), b.PowerState, b.CapabilityProfileID)
		x.ExpectedPowerState = b.PowerState
		digest := e.observeSystemGuest(ctx, *b, adapter, &x, 30*time.Second)
		if x.GuestManagementStatus == "ready" || x.GuestManagementStatus == "degraded" {
			if err := e.DB.ObserveMachine(ctx, b.ID, x); errors.Is(err, registry.ErrStaleObservation) {
				return false, nil
			} else if err == nil && digest != "" {
				return true, e.queueNativeSSH(ctx, *b, digest)
			}
		}
		return true, nil
	})
}

// RequestNativeSSH asks the published-listener sync job to update its identity
// and enrolled keys for an execution already held by an access request.
func (e *Engine) RequestNativeSSH(ctx context.Context, binding registry.Binding) error {
	if binding.Status != "current" || binding.ExecutionEpoch == 0 {
		return registry.ErrStaleObservation
	}
	profile, _, _, err := e.systemGuestProfile(ctx, binding)
	if err != nil {
		return err
	}
	if profile.BootMode != rt.BootSystem || !profile.ManagedSSH {
		return rt.ErrUnsupported
	}
	adapter, err := e.ForBinding(binding)
	if err != nil {
		return err
	}
	if _, ok := adapter.(rt.NativeGuestControl); !ok {
		return rt.ErrUnsupported
	}
	keys, err := e.authorizedSSHKeys(ctx)
	if err != nil {
		return err
	}
	return e.queueNativeSSH(ctx, binding, keysetDigest(keys))
}

func (e *Engine) queueNativeSSH(ctx context.Context, binding registry.Binding, digest string) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		return err
	}
	owner, err := e.DB.OwnerID(ctx)
	if err != nil {
		return err
	}
	request := JSON(nativeSSHRequest{KeysetDigest: digest, Execution: binding.ExecutionRef()})
	key := fmt.Sprintf("ssh-%s-%x-%d", binding.ID, sha256.Sum256(request), time.Now().Unix()/60)
	_, _, err = e.DB.Accept(ctx, registry.AcceptRequest{
		PrincipalID: owner, Epoch: ctl.ControlEpoch, Key: key, Scope: "POST /internal/ssh/" + binding.MachineID,
		MachineID: binding.MachineID, ExpectedGeneration: binding.Generation, Kind: "sync_keys",
		Request: request,
		AdmitRuntime: func(route rt.BundleRoute, _ string) error {
			if route.Key() != binding.BundleRoute().Key() {
				return rt.ErrUnsupported
			}
			return nil
		},
	})
	return err
}

func (j *Job) driveNativeSSH(ctx context.Context, routeError error) error {
	var request nativeSSHRequest
	if err := json.Unmarshal(j.Op.Request, &request); err != nil {
		return err
	}
	if j.Op.State == registry.Queued {
		if err := j.Stage(ctx, "preflight", ""); err != nil {
			return err
		}
	}
	guest, canManage := j.Runtime.(rt.NativeGuestControl)
	control, canInspect := j.Runtime.(rt.NativeControl)
	if routeError != nil || !canManage || !canInspect || request.KeysetDigest == "" {
		return j.fail(ctx, rt.ErrUnsupported)
	}
	profile, name, _, err := j.systemGuestProfile(ctx, j.Binding)
	if err != nil {
		return j.fail(ctx, err)
	}
	if profile.BootMode != rt.BootSystem || !profile.ManagedSSH {
		return j.fail(ctx, rt.ErrUnsupported)
	}
	ref := j.Binding.ExecutionRef()
	if request.Execution != ref {
		return j.fail(ctx, registry.ErrStaleObservation)
	}
	inventory, err := control.NativeInventory(ctx, ref)
	if errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	if err != nil || inventory.Inventory.SourceDisposition != "RUNNING" {
		return j.fail(ctx, &Failure{"STATE_CONFLICT", "managed SSH requires the current running execution"})
	}
	keys, err := j.authorizedSSHKeys(ctx)
	if err != nil {
		return j.fail(ctx, err)
	}
	if keysetDigest(keys) != request.KeysetDigest {
		return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectNone})
	}
	private, public, err := j.SSHHostKey(j.Op.MachineID)
	if err != nil {
		return j.fail(ctx, err)
	}
	if j.Intent.Stage != "native_ssh_sync" {
		if err := j.Stage(ctx, "native_ssh_sync", "running"); err != nil {
			return err
		}
	}
	// A replayed key-sync job can predate the first hostname observation.
	var previous nativeSSHEvidence
	if json.Unmarshal(j.Binding.GuestManagementEvidence, &previous) != nil || previous.Execution != ref {
		previous = nativeSSHEvidence{}
	}
	if name != "" && previous.Hostname != SanitizeGuestHostname(name) {
		previous.Hostname = j.reconcileGuestHostname(ctx, guest, j.Binding, ref, name)
		if previous.Hostname == "" {
			return j.fail(ctx, &Failure{"SSH_IDENTITY_UNCONFIRMED", "Guest hostname setup did not complete"})
		}
	}
	key, err := installSystemSSH(ctx, ref, guest, private, public, keys)
	if err != nil {
		return j.finish(ctx, registry.Failed, registry.TransitionRequest{
			Effect: registry.EffectPartial, Error: JSON(map[string]string{"code": "SSH_IDENTITY_UNCONFIRMED", "message": "Guest SSH listener verification did not complete"}),
		})
	}
	x := nativeObservation(j.Binding, ref, registry.PowerRunning, j.Binding.CapabilityProfileID)
	x.GuestManagementStatus = "ready"
	x.GuestManagementEvidence = JSON(nativeSSHEvidence{Ready: true, Key: key, KeysetDigest: request.KeysetDigest, Execution: ref,
		Hostname: previous.Hostname, GuestToolsDigest: previous.GuestToolsDigest, FileTransfer: previous.FileTransfer, ExecStream: previous.ExecStream})
	return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, Observation: &x})
}

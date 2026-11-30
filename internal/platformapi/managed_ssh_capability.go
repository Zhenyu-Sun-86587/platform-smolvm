package platformapi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

const managedSSHAccessCapability = "access.managed_ssh"

type managedSSHConstraints struct {
	ManageAllowed bool   `json:"manage_allowed"`
	Path          string `json:"path"`
	HostKeyStatus string `json:"host_key_status"`
	Reachability  string `json:"reachability"`
	AgentExec     string `json:"agent_exec_stream"`
}

type managedSSHView struct {
	capability  rt.Capability
	constraints managedSSHConstraints
}

type sshIdentityView struct {
	Ready bool   `json:"ssh_ready"`
	Key   string `json:"ssh_host_key,omitempty"`
}

type sshBindingView struct {
	Identity   sshIdentityView `json:"guest_management_evidence"`
	ManagedPin *sshManagedPin  `json:"managed_ssh_pin,omitempty"`
}

type sshManagedPin struct {
	Key       string          `json:"host_key"`
	Execution rt.ExecutionRef `json:"execution"`
	bindingID string
}

type machineSSHView struct {
	ID           string                   `json:"machine_id"`
	Capabilities map[string]rt.Capability `json:"capabilities"`
	Binding      *sshBindingView          `json:"binding,omitempty"`
}

// sshMachineView serves connection discovery from the registry without
// refreshing unrelated lifecycle policy from the Worker.
func (s *Server) sshMachineView(ctx context.Context, m registry.Machine, p auth.Principal) (machineSSHView, error) {
	template, err := s.DB.GetTemplate(ctx, m.TemplateID)
	if err != nil {
		return machineSSHView{}, err
	}
	spec, err := templates.ReadSpec(template)
	if err != nil {
		return machineSSHView{}, err
	}
	managed := spec.BootMode == rt.BootSystem && spec.ManagedSSH
	b := m.CurrentBinding
	v := machineView{Machine: m, Binding: b, PowerState: registry.PowerUnknown, Capabilities: map[string]rt.Capability{}}
	out := machineSSHView{ID: m.ID, Capabilities: v.Capabilities}
	if b != nil && m.DeletedAt == nil {
		if m.ObservedAt != nil && time.Since(*m.ObservedAt) <= time.Duration(s.Config.Lifecycle.StatusStale)*time.Second {
			v.PowerState = b.PowerState
			if b.WorkerID != "" && b.WorkerID != registry.LocalWorkerID {
				owner, err := s.DB.GetWorker(ctx, b.WorkerID)
				if err != nil {
					return machineSSHView{}, err
				}
				if owner.ObservedStatus != "ready" {
					v.PowerState = registry.PowerUnknown
				}
			}
		}
		var identity sshIdentityView
		switch {
		case b.RuntimeBundleID == "" && len(b.GuestManagementEvidence) > 0:
			if err := json.Unmarshal(b.GuestManagementEvidence, &identity); err != nil {
				return machineSSHView{}, err
			}
			if !identity.Ready {
				identity.Key = ""
			}
		case managed:
			key, err := lifecycle.ObservedSystemSSHKey(*b)
			if err != nil {
				return machineSSHView{}, err
			}
			identity = sshIdentityView{Ready: key != "", Key: key}
		}
		out.Binding = &sshBindingView{Identity: identity}
		if managed && b.Status == "current" && b.RuntimeBundleID != "" && b.RuntimeInstanceObjectID != "" && p.Allows(auth.ActionManage, m.ID) {
			private, public, err := s.SSHHostKey(m.ID)
			clear(private)
			if err != nil {
				return machineSSHView{}, err
			}
			out.Binding.ManagedPin = &sshManagedPin{Key: strings.TrimSpace(string(public)), Execution: b.ExecutionRef()}
			if pin, found := s.managedSSHPins.Load(m.ID); found {
				observed := pin.(sshManagedPin)
				if observed.bindingID == b.ID && observed.Execution == b.ExecutionRef() && observed.Key == out.Binding.ManagedPin.Key && b.PowerState == registry.PowerRunning {
					out.Binding.Identity = sshIdentityView{Ready: true, Key: observed.Key}
				} else if observed.Execution.ExecutionEpoch < b.ExecutionEpoch {
					s.managedSSHPins.CompareAndDelete(m.ID, observed)
				}
			}
		}
	}
	verified := out.Binding != nil && out.Binding.Identity.Ready
	v.managedSSH = s.managedSSHView(&v, managed, verified)
	v.projectManagedSSHPrincipal(p)
	return out, nil
}

func (v *machineView) projectManagedSSHPrincipal(p auth.Principal) {
	ssh := v.managedSSH
	ssh.constraints.ManageAllowed = p.Allows(auth.ActionManage, v.ID)
	ssh.capability.Constraints = lifecycle.JSON(ssh.constraints)
	v.Capabilities[managedSSHAccessCapability] = ssh.capability
}

func (s *Server) managedSSHView(v *machineView, profile bool, verifiedKey bool) managedSSHView {
	capability := s.managedSSHSupport(v, profile)
	constraints := managedSSHConstraints{Path: "unknown", HostKeyStatus: "unknown", Reachability: "unknown", AgentExec: "unknown"}
	if capability.Supported {
		constraints.Path = "configured"
		b := v.Binding
		if b.ObservedAt != nil && time.Since(*b.ObservedAt) <= time.Duration(s.Config.Lifecycle.StatusStale)*time.Second {
			switch v.PowerState {
			case registry.PowerRunning, registry.PowerStandby:
				constraints.HostKeyStatus = "unavailable"
				if verifiedKey {
					constraints.HostKeyStatus = "observed"
				}
				var evidence struct {
					Exec *rt.GuestExecStreamEvidence `json:"exec_stream"`
				}
				if json.Unmarshal(b.GuestManagementEvidence, &evidence) == nil && evidence.Exec != nil && evidence.Exec.Execution == b.ExecutionRef() {
					if evidence.Exec.Supported {
						constraints.AgentExec = "observed"
					} else {
						constraints.AgentExec = "unavailable"
						capability = rt.Capability{Status: "unsupported", ReasonCode: "MANAGED_SSH_AGENT_REQUIRED"}
					}
				}
			case registry.PowerStopped, registry.PowerHibernated:
				constraints.HostKeyStatus = "unavailable"
			}
		}
	}
	if capability.Status == "unsupported" {
		constraints.Path = "unavailable"
		constraints.Reachability = "unavailable"
	}
	return managedSSHView{capability: capability, constraints: constraints}
}

func (s *Server) managedSSHSupport(v *machineView, profile bool) rt.Capability {
	b := v.Binding
	if !profile || v.DeletedAt != nil || b != nil && b.RuntimeInstanceID == "" && b.RuntimeBundleID == "" {
		return rt.Capability{Status: "unsupported", ReasonCode: "MANAGED_SSH_PROFILE_REQUIRED"}
	}
	if b == nil || b.Status != "current" || b.Generation != v.BindingGeneration ||
		b.RuntimeInstanceID == "" || b.RuntimeBundleID == "" || b.RuntimeInstanceObjectID == "" {
		return rt.Capability{Status: "unknown", ReasonCode: "MANAGED_SSH_BINDING_UNVERIFIED"}
	}
	adapter, err := s.ForBinding(*b)
	if err != nil {
		return rt.Capability{Status: "unknown", ReasonCode: "MANAGED_SSH_WORKER_UNVERIFIED"}
	}
	_, native := adapter.(rt.NativeGuestControl)
	_, supported := lifecycle.PolicyClient(adapter, *b)
	if !native || !supported {
		return rt.Capability{Status: "unsupported", ReasonCode: "MANAGED_SSH_WORKER_REQUIRED"}
	}
	return rt.Capability{Status: "supported", Supported: true, ContractVersion: 1}
}

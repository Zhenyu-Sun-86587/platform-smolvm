package platformapi

import (
	"context"
	"encoding/json"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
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
	Name                  string                   `json:"name"`
	PowerState            registry.PowerState      `json:"power_state"`
	GuestManagementStatus string                   `json:"guest_management_status,omitempty"`
	ID                    string                   `json:"machine_id"`
	Capabilities          map[string]rt.Capability `json:"capabilities"`
	Binding               *sshBindingView          `json:"binding,omitempty"`
}

func (s *Server) managedSSHProfile(ctx context.Context, templateID string) (bool, error) {
	template, err := s.DB.GetTemplate(ctx, templateID)
	if err != nil {
		return false, err
	}
	spec, err := templates.ReadSpec(template)
	return spec.BootMode == rt.BootSystem && spec.ManagedSSH, err
}

// sshMachineView serves connection discovery from the registry without
// refreshing unrelated lifecycle policy from the Worker.
func (s *Server) sshMachineView(ctx context.Context, m registry.Machine, p auth.Principal) (machineSSHView, error) {
	managed, err := s.managedSSHProfile(ctx, m.TemplateID)
	if err != nil {
		return machineSSHView{}, err
	}
	b := m.CurrentBinding
	v := machineView{Machine: m, Binding: b, PowerState: registry.PowerUnknown, Capabilities: map[string]rt.Capability{}}
	out := machineSSHView{ID: m.ID, Name: m.Name, Capabilities: v.Capabilities}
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
			key, err := s.SSHHostPublicKey(m.ID)
			if err != nil {
				return machineSSHView{}, err
			}
			out.Binding.ManagedPin = &sshManagedPin{Key: key, Execution: b.ExecutionRef()}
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
	out.PowerState = v.PowerState
	if b != nil && out.PowerState != registry.PowerUnknown {
		out.GuestManagementStatus = b.GuestManagementStatus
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
	_, capability, _ := s.managedSSHWorker(v, profile)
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

func (s *Server) managedSSHWorker(v *machineView, profile bool) (workerclient.LifecycleControl, rt.Capability, error) {
	b := v.Binding
	if !profile || v.DeletedAt != nil || b != nil && b.RuntimeInstanceID == "" && b.RuntimeBundleID == "" {
		return nil, rt.Capability{Status: "unsupported", ReasonCode: "MANAGED_SSH_PROFILE_REQUIRED"}, managedSSHCapability("MANAGED_SSH_PROFILE_REQUIRED", "managed SSH requires a qualified native System template")
	}
	if b == nil || b.Status != "current" || b.Generation != v.BindingGeneration || b.RuntimeInstanceID == "" || b.RuntimeBundleID == "" || b.RuntimeInstanceObjectID == "" {
		return nil, rt.Capability{Status: "unknown", ReasonCode: "MANAGED_SSH_BINDING_UNVERIFIED"}, registry.ErrPowerState
	}
	adapter, err := s.ForBinding(*b)
	if err != nil {
		return nil, rt.Capability{Status: "unknown", ReasonCode: "MANAGED_SSH_WORKER_UNVERIFIED"}, err
	}
	_, native := adapter.(rt.NativeGuestControl)
	worker, supported := lifecycle.PolicyClient(adapter, *b)
	if !native || !supported {
		reason := managedSSHCapability("MANAGED_SSH_WORKER_REQUIRED", "managed SSH requires the native Worker access controller")
		if !native {
			reason = managedSSHCapability("MANAGED_SSH_PROFILE_REQUIRED", "managed SSH requires a qualified native System template")
		}
		return nil, rt.Capability{Status: "unsupported", ReasonCode: "MANAGED_SSH_WORKER_REQUIRED"}, reason
	}
	return worker, rt.Capability{Status: "supported", Supported: true, ContractVersion: 1}, nil
}

func (s *Server) managedSSHBinding(ctx context.Context, mid string) (registry.Binding, workerclient.LifecycleControl, error) {
	m, err := s.DB.GetMachine(ctx, mid)
	if err != nil {
		return registry.Binding{}, nil, err
	}
	if m.DeletedAt != nil {
		return registry.Binding{}, nil, registry.ErrNotFound
	}
	profile, err := s.managedSSHProfile(ctx, m.TemplateID)
	if err != nil {
		return registry.Binding{}, nil, err
	}
	worker, _, err := s.managedSSHWorker(&machineView{Machine: m, Binding: m.CurrentBinding}, profile)
	if err != nil {
		return registry.Binding{}, nil, err
	}
	return *m.CurrentBinding, worker, nil
}

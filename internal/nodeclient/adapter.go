package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

// Adapter addresses one registered runtime route on one enrolled Worker.
type Adapter struct {
	rt.UnsupportedOperations
	client             *Client
	scope              nodeproto.Route
	backupSourceBundle string
}

var (
	_ rt.Adapter                          = (*Adapter)(nil)
	_ rt.NativeStopControl                = (*Adapter)(nil)
	_ rt.NativeLauncher                   = (*Adapter)(nil)
	_ rt.NativeForkControl                = (*Adapter)(nil)
	_ rt.ForkRetryControl                 = (*Adapter)(nil)
	_ rt.ForkCancelControl                = (*Adapter)(nil)
	_ rt.StatePointControl                = (*Adapter)(nil)
	_ rt.NativeGuestControl               = (*Adapter)(nil)
	_ rt.BootEnvironmentLauncher          = (*Adapter)(nil)
	_ rt.MigrationBootEnvironmentLauncher = (*Adapter)(nil)
	_ rt.GuestRelayBridge                 = (*Adapter)(nil)
	_ rt.VolumeControl                    = (*Adapter)(nil)
	_ rt.VolumeConsumerResolver           = (*Adapter)(nil)
)

func (c *Client) Adapter(route nodeproto.Route) *Adapter {
	return &Adapter{client: c, scope: route}
}

func (a *Adapter) Route() nodeproto.Route { return a.scope }

func (a *Adapter) routeInfo() nodeproto.RouteInfo {
	a.client.mu.RLock()
	defer a.client.mu.RUnlock()
	return a.client.routeInfo[a.scope]
}

func (a *Adapter) NativeStopContract() bool { return a.routeInfo().NativeStop }

func (a *Adapter) NativeStandbyContract() bool { return a.routeInfo().NativeStandby }

func (a *Adapter) GuestRelaySupported() bool { return a.routeInfo().GuestRelay }

func (a *Adapter) AcceptGuestRelay(ctx context.Context, in rt.GuestRelayScope) (net.Conn, error) {
	return openStream(ctx, a, nodeproto.GuestRelayStreamPath, in)
}

func (a *Adapter) AuthorizeGuestRelay(ctx context.Context) error {
	return a.client.authorizeRequest(ctx)
}

func (c *Client) Sample(ctx context.Context, in nodeproto.SampleRequest) (nodeproto.SampleReply, error) {
	return request[nodeproto.SampleRequest, nodeproto.SampleReply](ctx, c, nodeproto.Route{}, nodeproto.SamplePath, in)
}

func (a *Adapter) ResolveLaunchNetwork(ctx context.Context, selection *rt.LaunchNetwork) (*rt.LaunchNetwork, error) {
	return call[*rt.LaunchNetwork, *rt.LaunchNetwork](ctx, a, nodeproto.WorkerPath+"resolve-network", selection)
}

func (a *Adapter) Admit(action string) error {
	if slices.Contains(a.routeInfo().AdmittedActions, action) {
		return nil
	}
	return rt.ErrUnsupported
}

func (a *Adapter) MachineMetrics(ctx context.Context, name string, execution rt.ExecutionRef) (rt.Metrics, error) {
	return call[nodeproto.MachineMetrics, rt.Metrics](ctx, a, nodeproto.MachineMetricsPath, nodeproto.MachineMetrics{Name: name, Execution: execution})
}

func (a *Adapter) Health(ctx context.Context) (rt.Health, error) {
	return call[nodeproto.Empty, rt.Health](ctx, a, nodeproto.HealthPath, nodeproto.Empty{})
}

func (a *Adapter) Ready(ctx context.Context) error {
	_, err := call[nodeproto.Empty, nodeproto.Empty](ctx, a, nodeproto.ReadyPath, nodeproto.Empty{})
	return err
}

func (a *Adapter) Observe(ctx context.Context, name string) (rt.Observation, error) {
	return call[nodeproto.Name, rt.Observation](ctx, a, nodeproto.ObservePath, nodeproto.Name{Name: name})
}

func (a *Adapter) Capacity(ctx context.Context) (rt.Capacity, error) {
	return call[nodeproto.Empty, rt.Capacity](ctx, a, nodeproto.CapacityPath, nodeproto.Empty{})
}

func (a *Adapter) DiscoverExecution(ctx context.Context, name string) (rt.ExecutionRef, error) {
	return call[nodeproto.Name, rt.ExecutionRef](ctx, a, nodeproto.DiscoverExecutionPath, nodeproto.Name{Name: name})
}

func (a *Adapter) DiscoverLaunchBinding(ctx context.Context, name string) (rt.LaunchBinding, error) {
	return call[nodeproto.Name, rt.LaunchBinding](ctx, a, nodeproto.DiscoverBindingPath, nodeproto.Name{Name: name})
}

func (a *Adapter) NativeInventory(ctx context.Context, expected rt.ExecutionRef) (rt.NativeInventory, error) {
	inventory, err := call[rt.ExecutionRef, nodeproto.Inventory](ctx, a, nodeproto.InventoryPath, expected)
	inventory.Native.Capabilities = inventory.Capabilities
	return inventory.Native, err
}

func (a *Adapter) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	return call[nodeproto.Operation, rt.OperationReceipt](ctx, a, nodeproto.QueryOperationPath, nodeproto.Operation{OperationID: id})
}

func (a *Adapter) WaitOperationChange(ctx context.Context, change rt.OperationChange) (bool, error) {
	if !a.routeInfo().WaitOperation {
		return false, rt.ErrUnsupported
	}
	out, err := call[rt.OperationChange, nodeproto.OperationChanged](ctx, a, nodeproto.WaitOperationPath, change)
	return out.Changed, err
}

func (a *Adapter) ReconcileKnown(ctx context.Context, in nodeproto.ReconcileRequest) (nodeproto.ReconcileResult, error) {
	return call[nodeproto.ReconcileRequest, nodeproto.ReconcileResult](ctx, a, nodeproto.ReconcileKnownPath, in)
}

func (a *Adapter) SubmitLaunch(ctx context.Context, in rt.LaunchSubmission) (rt.OperationReceipt, error) {
	return call[rt.LaunchSubmission, rt.OperationReceipt](ctx, a, nodeproto.SubmitLaunchPath, in)
}

func (a *Adapter) SubmitNative(ctx context.Context, in rt.NativeSubmission) (rt.OperationReceipt, error) {
	return call[rt.NativeSubmission, rt.OperationReceipt](ctx, a, nodeproto.SubmitPowerPath, in)
}

func (a *Adapter) SubmitFork(ctx context.Context, in rt.ForkSubmission) (rt.OperationReceipt, error) {
	return call[rt.ForkSubmission, rt.OperationReceipt](ctx, a, nodeproto.SubmitForkPath, in)
}

func (a *Adapter) RetryFork(ctx context.Context, id string, in rt.ForkControl) (rt.OperationReceipt, error) {
	return call[nodeproto.ForkControl, rt.OperationReceipt](ctx, a, nodeproto.RetryForkPath, nodeproto.ForkControl{OperationID: id, Control: in})
}

func (a *Adapter) CancelFork(ctx context.Context, id string, in rt.ForkControl) (rt.OperationReceipt, error) {
	return call[nodeproto.ForkControl, rt.OperationReceipt](ctx, a, nodeproto.CancelForkPath, nodeproto.ForkControl{OperationID: id, Control: in})
}

func (a *Adapter) SubmitStatePoint(ctx context.Context, in rt.StatePointSubmission) (rt.OperationReceipt, error) {
	return call[rt.StatePointSubmission, rt.OperationReceipt](ctx, a, nodeproto.SubmitStatePointPath, in)
}

func (a *Adapter) StatePointCapability(ctx context.Context, kind string) (rt.Capability, error) {
	return call[nodeproto.Kind, rt.Capability](ctx, a, nodeproto.StatePointCapPath, nodeproto.Kind{Kind: kind})
}

func (a *Adapter) SystemBoot(ctx context.Context) (rt.Capability, error) {
	profiles, err := a.SystemLaunchCapabilities(ctx)
	return profiles.Boot, err
}

func (a *Adapter) SystemLaunchCapabilities(ctx context.Context) (rt.SystemLaunchProfiles, error) {
	out, err := call[nodeproto.Empty, nodeproto.SystemLaunchCapabilities](ctx, a, nodeproto.BootCapabilityPath, nodeproto.Empty{})
	unknown := rt.FullStateCapabilities(false)[rt.KernelCowLaunchCapability]
	if err != nil {
		return rt.SystemLaunchProfiles{Boot: unknown, Growth: unknown, KernelCow: unknown}, err
	}
	if out.KernelCow.Status == "" {
		out.KernelCow = unknown
	}
	return rt.SystemLaunchProfiles{Boot: out.Boot, Growth: out.Growth, KernelCow: out.KernelCow}, nil
}

func (a *Adapter) GuestPing(ctx context.Context, ref rt.ExecutionRef) error {
	_, err := call[rt.ExecutionRef, nodeproto.Empty](ctx, a, nodeproto.GuestPingPath, ref)
	return err
}

func (a *Adapter) GuestCapabilities(ctx context.Context, ref rt.ExecutionRef) ([]string, error) {
	return call[rt.ExecutionRef, []string](ctx, a, nodeproto.GuestCapabilitiesPath, ref)
}

func (a *Adapter) GuestExec(ctx context.Context, ref rt.ExecutionRef, in rt.ExecRequest) (rt.ExecResult, error) {
	return call[nodeproto.GuestExec, rt.ExecResult](ctx, a, nodeproto.GuestExecPath, nodeproto.GuestExec{Expected: ref, Exec: in})
}

func (a *Adapter) GuestUpload(ctx context.Context, ref rt.ExecutionRef, path string, source io.Reader, options rt.FileOptions) error {
	if options.Size > rt.PrivateGuestUploadLimit {
		return rt.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(source, rt.PrivateGuestUploadLimit+1))
	if err != nil {
		return err
	}
	if len(data) > rt.PrivateGuestUploadLimit || (options.Size >= 0 && int64(len(data)) != options.Size) {
		return rt.ErrInvalid
	}
	_, err = call[nodeproto.GuestUpload, nodeproto.Empty](ctx, a, nodeproto.GuestUploadPath,
		nodeproto.GuestUpload{Expected: ref, Path: path, Options: options, Contents: data})
	return err
}

func (a *Adapter) SubmitLaunchEnvironment(ctx context.Context, launch rt.LaunchSubmission, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	return a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{Launch: &launch, Environment: attempt, Nonce: nonce}, values)
}

func (a *Adapter) CheckMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket) error {
	_, err := a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{Migration: &nodeproto.MigrationBootEnvironment{Ticket: ticket, Probe: true}}, nil)
	return err
}

func (a *Adapter) SubmitMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	return a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{Migration: &nodeproto.MigrationBootEnvironment{Ticket: ticket}, Environment: attempt, Nonce: nonce}, values)
}

func (a *Adapter) submitBootEnvironment(ctx context.Context, in nodeproto.BootEnvironment, values map[string]string) (rt.OperationReceipt, error) {
	if !a.routeInfo().BootEnvironment {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	in.Values = make(map[string][]byte, len(values))
	defer func() {
		for _, data := range in.Values {
			clear(data)
		}
	}()
	for key, value := range values {
		in.Values[key] = []byte(value)
	}
	out, err := call[nodeproto.BootEnvironment, rt.OperationReceipt](ctx, a, nodeproto.SubmitBootEnvironmentPath, in)
	var refusal *rt.Error
	if errors.As(err, &refusal) && refusal.NativeCode == "E_CAPABILITY_UNSUPPORTED" {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	return out, err
}

func (a *Adapter) DiscoverVolumeConsumer(ctx context.Context, name string) (rt.ExecutionRef, error) {
	return call[nodeproto.Name, rt.ExecutionRef](ctx, a, nodeproto.VolumeConsumerPath, nodeproto.Name{Name: name})
}

func (a *Adapter) ObserveVolume(ctx context.Context, volume, owner string) (rt.VolumeObservation, error) {
	in := nodeproto.VolumeLookup{VolumeID: volume, OwnerID: owner}
	out, err := call[nodeproto.VolumeLookup, rt.VolumeObservation](ctx, a, nodeproto.VolumeObservePath, in)
	if err == nil && !nodeproto.VolumeMatches(a.scope, in, out) {
		return rt.VolumeObservation{}, rt.ErrUnsupported
	}
	return out, err
}

func (a *Adapter) ApplyVolume(ctx context.Context, input rt.VolumeMutation) (rt.VolumeReceipt, error) {
	in := nodeproto.VolumeMutation{OperationID: input.OperationID, RequestDigest: input.RequestDigest, VolumeID: input.VolumeID,
		OwnerID: input.OwnerID, ExpectedRevision: input.ExpectedRevision}
	d := json.NewDecoder(bytes.NewReader(input.Command))
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&in.Command) != nil || d.Decode(&extra) != io.EOF {
		return rt.VolumeReceipt{}, rt.ErrInvalid
	}
	out, err := call[nodeproto.VolumeMutation, rt.VolumeReceipt](ctx, a, nodeproto.VolumeApplyPath, in)
	if err == nil && (out.Schema != "VolumeOperation/1" || out.OperationID != input.OperationID ||
		!nodeproto.VolumeMatches(a.scope, nodeproto.VolumeLookup{VolumeID: input.VolumeID, OwnerID: input.OwnerID}, out.Volume)) {
		return rt.VolumeReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeUnknown}
	}
	return out, err
}

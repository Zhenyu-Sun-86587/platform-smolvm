package nodegateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/smolvm"
	"sandbox-platform/internal/runtime/workerclient"
)

func require[T any](route Route) (T, error) {
	a, ok := route.Adapter.(T)
	if !ok {
		return a, rt.ErrUnsupported
	}
	return a, nil
}

func typedRPC[A, In, Out any](s *Server, mux *http.ServeMux, path string, f func(context.Context, A, Route, In) (Out, error)) {
	rpc(s, mux, path, func(ctx context.Context, route Route, in In) (Out, error) {
		a, err := require[A](route)
		if err != nil {
			var zero Out
			return zero, err
		}
		return f(ctx, a, route, in)
	})
}

func typedGuestRPC[In, Out any](s *Server, mux *http.ServeMux, path string, refOf func(In) rt.ExecutionRef,
	f func(context.Context, rt.NativeGuestControl, In) (Out, error)) {
	guestRPC(s, mux, path, func(ctx context.Context, route Route, in In) (Out, error) {
		var zero Out
		if !nodeproto.ValidExecution(refOf(in)) {
			return zero, rt.ErrInvalid
		}
		a, err := require[rt.NativeGuestControl](route)
		if err != nil {
			return zero, err
		}
		return f(ctx, a, in)
	})
}

func persistJournal(ctx context.Context, fn func(context.Context) error) error {
	persist, finish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer finish()
	return fn(persist)
}

func (s *Server) registerRuntimeRPC(mux *http.ServeMux) {
	rpc(s, mux, nodeproto.HealthPath, func(ctx context.Context, route Route, _ nodeproto.Empty) (rt.Health, error) {
		return route.Adapter.Health(ctx)
	})
	rpc(s, mux, nodeproto.ReadyPath, func(ctx context.Context, route Route, _ nodeproto.Empty) (nodeproto.Empty, error) {
		return nodeproto.Empty{}, route.Adapter.Ready(ctx)
	})
	rpc(s, mux, nodeproto.ObservePath, func(ctx context.Context, route Route, in nodeproto.Name) (rt.Observation, error) {
		return route.Adapter.Observe(ctx, in.Name)
	})
	typedRPC(s, mux, nodeproto.MachineMetricsPath, func(ctx context.Context, a interface {
		MachineMetrics(context.Context, string, rt.ExecutionRef) (rt.Metrics, error)
	}, _ Route, in nodeproto.MachineMetrics) (rt.Metrics, error) {
		if err := smolvm.ValidateName(in.Name); err != nil || !nodeproto.ValidExecution(in.Execution) {
			return rt.Metrics{}, rt.ErrInvalid
		}
		return a.MachineMetrics(ctx, in.Name, in.Execution)
	})
	rpc(s, mux, nodeproto.CapacityPath, func(ctx context.Context, route Route, _ nodeproto.Empty) (rt.Capacity, error) {
		return route.Adapter.Capacity(ctx)
	})
	typedRPC(s, mux, nodeproto.DiscoverExecutionPath, func(ctx context.Context, a rt.NativeControl, _ Route, in nodeproto.Name) (rt.ExecutionRef, error) {
		return a.DiscoverExecution(ctx, in.Name)
	})
	rpc(s, mux, nodeproto.DiscoverBindingPath, func(ctx context.Context, route Route, in nodeproto.Name) (rt.LaunchBinding, error) {
		return discoverBinding(ctx, route, in.Name)
	})
	typedRPC(s, mux, nodeproto.InventoryPath, func(ctx context.Context, a rt.NativeControl, _ Route, in rt.ExecutionRef) (nodeproto.Inventory, error) {
		inventory, err := a.NativeInventory(ctx, in)
		return nodeproto.Inventory{Native: inventory, Capabilities: inventory.Capabilities}, err
	})
	typedRPC(s, mux, nodeproto.BootCapabilityPath, func(ctx context.Context, a interface {
		SystemLaunchCapabilities(context.Context) (rt.SystemLaunchProfiles, error)
	}, route Route, _ nodeproto.Empty) (nodeproto.SystemLaunchCapabilities, error) {
		if len(route.RootGenerations) == 0 {
			u := rt.Capability{Status: "unsupported", ReasonCode: "NODE_ROOT_GENERATION_UNAVAILABLE"}
			return nodeproto.SystemLaunchCapabilities{Boot: u, Growth: u, KernelCow: u}, nil
		}
		p, err := a.SystemLaunchCapabilities(ctx)
		return nodeproto.SystemLaunchCapabilities{Boot: p.Boot, Growth: p.Growth, KernelCow: p.KernelCow}, err
	})
	typedRPC(s, mux, nodeproto.StatePointCapPath, func(ctx context.Context, a rt.StatePointControl, _ Route, in nodeproto.Kind) (rt.Capability, error) {
		return a.StatePointCapability(ctx, in.Kind)
	})
	s.registerMutations(mux)
	scopedRPC(s, mux, nodeproto.QueryOperationPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.Operation) (rt.OperationReceipt, error) {
		return s.queryOperation(ctx, scope, route, in.OperationID)
	})
	scopedRPC(s, mux, nodeproto.ForkEvidencePath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.ForkEvidenceQuery) (rt.ForkEvidencePage, error) {
		control, err := require[rt.ForkEvidenceControl](route)
		if err != nil {
			return rt.ForkEvidencePage{}, err
		}
		page, err := control.ForkEvidence(ctx, in)
		var fault *workerclient.Fault
		if errors.As(err, &fault) && fault.Code == "E_STALE_REVISION" {
			// A rejected page has no source namespace to check. Prove it
			// from the scoped operation before forwarding a native refusal.
			receipt, queryErr := s.queryOperation(ctx, scope, route, in.OperationID)
			if queryErr != nil {
				return rt.ForkEvidencePage{}, queryErr
			}
			if receipt.OperationID != in.OperationID || receipt.BundleDigest != scope.BundleDigest ||
				!nodeproto.OwnsManagedInstance(scope.LocalInstanceID, receipt.InstanceID) {
				return rt.ForkEvidencePage{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
			}
			if !rt.IsNativeFork(receipt.Kind) || receipt.Revision <= in.Revision {
				return rt.ForkEvidencePage{}, err
			}
			return rt.ForkEvidencePage{}, nativeRefused(fault.Code)
		}
		if err == nil && (page.BundleDigest != scope.BundleDigest || !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, page.InstanceID)) {
			return rt.ForkEvidencePage{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
		}
		return page, err
	})
	scopedRPC(s, mux, nodeproto.ReconcileKnownPath, s.reconcileKnown)
	typedGuestRPC(s, mux, nodeproto.GuestPingPath, func(in rt.ExecutionRef) rt.ExecutionRef { return in },
		func(ctx context.Context, a rt.NativeGuestControl, in rt.ExecutionRef) (nodeproto.Empty, error) {
			return nodeproto.Empty{}, a.GuestPing(ctx, in)
		})
	typedGuestRPC(s, mux, nodeproto.GuestExecPath, func(in nodeproto.GuestExec) rt.ExecutionRef { return in.Expected },
		func(ctx context.Context, a rt.NativeGuestControl, in nodeproto.GuestExec) (rt.ExecResult, error) {
			return a.GuestExec(ctx, in.Expected, in.Exec)
		})
	typedGuestRPC(s, mux, nodeproto.GuestUploadPath, func(in nodeproto.GuestUpload) rt.ExecutionRef { return in.Expected },
		func(ctx context.Context, a rt.NativeGuestControl, in nodeproto.GuestUpload) (nodeproto.Empty, error) {
			if len(in.Contents) > rt.PrivateGuestUploadLimit {
				return nodeproto.Empty{}, rt.ErrInvalid
			}
			return nodeproto.Empty{}, a.GuestUpload(ctx, in.Expected, in.Path, bytes.NewReader(in.Contents), in.Options)
		})
}

func scopedRPC[In, Out any](s *Server, mux *http.ServeMux, path string, f func(context.Context, nodeproto.Route, Route, In) (Out, error)) {
	serverRPC(s, mux, path, s.control, 15*time.Second, true, f)
}

func guestRPC[In, Out any](s *Server, mux *http.ServeMux, path string, f func(context.Context, Route, In) (Out, error)) {
	serverRPC(s, mux, path, s.guest, 130*time.Second, true, func(ctx context.Context, _ nodeproto.Route, route Route, in In) (Out, error) {
		return f(ctx, route, in)
	})
}

func discoverBinding(ctx context.Context, route Route, name string) (rt.LaunchBinding, error) {
	if a, err := require[interface {
		DiscoverLaunchBinding(context.Context, string) (rt.LaunchBinding, error)
	}](route); err == nil {
		return a.DiscoverLaunchBinding(ctx, name)
	}
	return rt.LaunchBinding{}, rt.ErrUnsupported
}

func (s *Server) registerMutations(mux *http.ServeMux) {
	scopedRPC(s, mux, nodeproto.SubmitPowerPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.NativeSubmission) (rt.OperationReceipt, error) {
		if !nodeproto.ValidExecution(in.Expected) || rt.NativePowerCapability(in.Kind) == "" {
			return rt.OperationReceipt{}, rt.ErrInvalid
		}
		a, err := require[rt.NativeControl](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		command := nativeCommand(in.Expected, in.Kind, in.RequestDigest)
		return s.submit(ctx, scope, in.OperationID, submitStep, command, in, a, func(ctx context.Context) (rt.OperationReceipt, error) {
			return a.SubmitNative(ctx, in)
		}, false, in.Kind == rt.Wake)
	})
	scopedRPC(s, mux, nodeproto.SubmitLaunchPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.LaunchSubmission) (rt.OperationReceipt, error) {
		if err := validateLaunch(route, in); err != nil {
			return rt.OperationReceipt{}, err
		}
		a, err := require[rt.NativeLauncher](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		command := bindingCommand(in.Expected, in.Kind, in.RequestDigest)
		return s.submit(ctx, scope, in.OperationID, submitStep, command, in, a, func(ctx context.Context) (rt.OperationReceipt, error) {
			return a.SubmitLaunch(ctx, in)
		}, in.Expected.ExecutionEpoch == 0, true)
	})
	scopedRPC(s, mux, nodeproto.SubmitStatePointPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.StatePointSubmission) (rt.OperationReceipt, error) {
		if !validBinding(in.Expected) || !rt.ManagedStatePoint(in.Kind) || !nodeproto.ValidID(in.Parameters.CaptureID) ||
			(in.Kind == rt.VMRestore) != (in.Expected.IncarnationID == nil) {
			return rt.OperationReceipt{}, rt.ErrInvalid
		}
		a, err := require[rt.StatePointControl](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		command := bindingCommand(in.Expected, in.Kind, in.RequestDigest)
		return s.submit(ctx, scope, in.OperationID, submitStep, command, in, a, func(ctx context.Context) (rt.OperationReceipt, error) {
			return a.SubmitStatePoint(ctx, in)
		}, false, in.Kind == rt.VMRestore || in.Kind == rt.VMRollback)
	})
	scopedRPC(s, mux, nodeproto.SubmitForkPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.ForkSubmission) (rt.OperationReceipt, error) {
		children := in.Parameters.Children
		admission := rt.ForkAdmission(in.Parameters.Admission)
		if !nodeproto.ValidExecution(in.Expected) || !rt.IsNativeFork(in.Kind) || len(children) == 0 || len(children) > rt.MaxForkChildren ||
			(in.Kind == rt.IndependentFork && len(children) != 1) || (admission != rt.ForkAllOrReject && admission != rt.ForkBestEffort) {
			return rt.OperationReceipt{}, rt.ErrInvalid
		}
		for _, child := range children {
			if err := smolvm.ValidateName(child); err != nil {
				return rt.OperationReceipt{}, err
			}
		}
		a, err := require[rt.NativeForkControl](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		command := nativeCommand(in.Expected, in.Kind, in.RequestDigest)
		return s.submit(ctx, scope, in.OperationID, submitStep, command, in, a, func(ctx context.Context) (rt.OperationReceipt, error) {
			return a.SubmitFork(ctx, in)
		}, true, true)
	})
	scopedRPC(s, mux, nodeproto.RetryForkPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.ForkControl) (rt.OperationReceipt, error) {
		a, err := require[rt.ForkRetryControl](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		return s.controlFork(ctx, scope, route, in, "retry", a.RetryFork)
	})
	scopedRPC(s, mux, nodeproto.CancelForkPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.ForkControl) (rt.OperationReceipt, error) {
		a, err := require[rt.ForkCancelControl](route)
		if err != nil {
			return rt.OperationReceipt{}, err
		}
		return s.controlFork(ctx, scope, route, in, "cancel", a.CancelFork)
	})
}

func validBinding(in rt.LaunchBinding) bool {
	return nodeproto.ValidID(in.InstanceID) && in.ExecutionEpoch >= 0 &&
		(in.IncarnationID == nil || (in.ExecutionEpoch > 0 && nodeproto.ValidID(*in.IncarnationID)))
}

func validateLaunch(route Route, in rt.LaunchSubmission) error {
	p := in.Parameters
	if !validBinding(in.Expected) || in.Expected.IncarnationID != nil || in.Kind != rt.Launch || smolvm.ValidateName(p.Name) != nil ||
		p.BootProfile != rt.SystemBootProfile || p.Init != "/sbin/init" || p.CPUs == 0 || p.MemoryMiB == 0 || len(p.Disks) == 0 {
		return rt.ErrInvalid
	}
	roots := 0
	for _, disk := range p.Disks {
		if disk.Role == "root" {
			roots++
			if !route.RootGenerations[disk.GenerationID] {
				return rt.ErrUnsupported
			}
		}
		if !nodeproto.ValidID(disk.AttachmentID) || !nodeproto.ValidID(disk.DeviceID) ||
			(disk.GenerationID != "" && !nodeproto.ValidID(disk.GenerationID)) ||
			(disk.VolumeID != "" && !nodeproto.ValidID(disk.VolumeID)) {
			return rt.ErrInvalid
		}
	}
	if roots != 1 {
		return rt.ErrInvalid
	}
	if route.ResolveNetwork == nil {
		if p.Network != nil {
			return rt.ErrUnsupported
		}
		return nil
	}
	resolved, err := route.ResolveNetwork(p.Network)
	if err != nil {
		return err
	}
	if (resolved == nil) != (p.Network == nil) || (resolved != nil && *resolved != *p.Network) {
		return rt.ErrInvalid
	}
	return nil
}

func bindingCommand(binding rt.LaunchBinding, kind, digest string) commandScope {
	return commandScope{InstanceID: binding.InstanceID, Incarnation: binding.IncarnationID, Epoch: binding.ExecutionEpoch, Kind: kind, Native: digest}
}

func nativeCommand(ref rt.ExecutionRef, kind, digest string) commandScope {
	return bindingCommand(rt.LaunchBinding{InstanceID: ref.InstanceID, IncarnationID: &ref.IncarnationID, ExecutionEpoch: ref.ExecutionEpoch}, kind, digest)
}

func uncertain() error { return &nodeproto.Failure{Code: nodeproto.CodeUnknown} }

func (s *Server) submit(ctx context.Context, route nodeproto.Route, id, step string, scope commandScope, in any, backend rt.NativeControl,
	send func(context.Context) (rt.OperationReceipt, error), activeOnly, blockedByDrain bool) (receipt rt.OperationReceipt, err error) {
	if !nodeproto.ValidID(id) || !nodeproto.ValidDigest(scope.Native) {
		return receipt, rt.ErrInvalid
	}
	scope.Route = route
	raw, err := json.Marshal(in)
	if err != nil {
		return receipt, err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	entry, first, err := s.journal.begin(ctx, id, step, scope, digest, activeOnly, blockedByDrain)
	if err != nil {
		return receipt, err
	}
	if entry.Receipt != nil {
		return *entry.Receipt, nil
	}
	if entry.Refusal != "" {
		return receipt, nativeRefused(entry.Refusal)
	}
	if !first {
		if step != submitStep {
			// Native QueryOperation exposes the current fork result but does not
			// identify the individual control request that advanced its revision.
			return receipt, uncertain()
		}
		receipt, err = backend.QueryOperation(ctx, id)
		if err != nil || !scope.verifies(id, receipt) {
			return rt.OperationReceipt{}, uncertain()
		}
		if err := s.journal.remember(ctx, id, step, receipt); err != nil {
			return rt.OperationReceipt{}, uncertain()
		}
		return receipt, nil
	}

	// The durable record is the send fence. A client disconnect cannot stop
	// an accepted operation or allow either side to send it a second time.
	dispatch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	receipt, err = send(dispatch)
	if retry, ok := in.(nodeproto.ForkControl); ok && strings.HasPrefix(step, "retry:") && errors.Is(err, rt.ErrResourcePressure) {
		// A retry refusal is conclusive only when the identical, settled
		// original revision is still present at the Worker.
		current, queryErr := backend.QueryOperation(dispatch, id)
		if queryErr == nil && scope.verifies(id, current) && current.Revision == retry.Control.ExpectedRevision &&
			current.Phase == "COMPLETED" && current.Fork != nil && current.Fork.SourceReleased && current.Fork.Stage == "complete" {
			if persistJournal(ctx, func(p context.Context) error { return s.journal.refuse(p, id, step, "E_RESOURCE_PRESSURE") }) == nil {
				return rt.OperationReceipt{}, nativeRefused("E_RESOURCE_PRESSURE")
			}
		}
	}
	if (err != nil || !scope.verifies(id, receipt)) && step == submitStep {
		var fault *rt.Error
		confirmedRefusal := errors.As(err, &fault) && nodeproto.NativeRefusal(fault.NativeCode)
		receipt, err = backend.QueryOperation(dispatch, id)
		if confirmedRefusal && nativeNotFound(err) {
			if persistJournal(ctx, func(p context.Context) error { return s.journal.refuse(p, id, step, fault.NativeCode) }) != nil {
				return rt.OperationReceipt{}, uncertain()
			}
			return rt.OperationReceipt{}, nativeRefused(fault.NativeCode)
		}
	}
	if err != nil || !scope.verifies(id, receipt) ||
		persistJournal(ctx, func(p context.Context) error { return s.journal.remember(p, id, step, receipt) }) != nil {
		return rt.OperationReceipt{}, uncertain()
	}
	return receipt, nil
}

func (s *Server) controlFork(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.ForkControl, action string,
	send func(context.Context, string, rt.ForkControl) (rt.OperationReceipt, error)) (rt.OperationReceipt, error) {
	if !nodeproto.ValidID(in.OperationID) || !nodeproto.ValidExecution(in.Control.Expected) || in.Control.ExpectedRevision < 1 {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	a, err := require[rt.NativeControl](route)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	original, err := s.queryOperation(ctx, scope, route, in.OperationID)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	command := nativeCommand(in.Control.Expected, original.Kind, in.Control.RequestDigest)
	command.Route = scope
	if !rt.IsNativeFork(original.Kind) || !command.verifies(in.OperationID, original) {
		return rt.OperationReceipt{}, rt.ErrConflict
	}
	return s.submit(ctx, scope, in.OperationID, action+":"+strconv.FormatInt(in.Control.ExpectedRevision, 10),
		command, in, a, func(ctx context.Context) (rt.OperationReceipt, error) {
			return send(ctx, in.OperationID, in.Control)
		}, action == "retry", action == "retry")
}

func (s *Server) queryOperation(ctx context.Context, scope nodeproto.Route, route Route, id string) (rt.OperationReceipt, error) {
	if !nodeproto.ValidID(id) {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	a, err := require[rt.NativeControl](route)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	entry, err := journalLookup(ctx, s.journal.db, id, submitStep)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return rt.OperationReceipt{}, err
	}
	retained := err == nil
	if retained && entry.Scope.Route != scope {
		return rt.OperationReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
	}
	var volumeUncertain bool
	if !retained {
		volume, err := lookupVolume(ctx, s.journal.db, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return rt.OperationReceipt{}, err
		}
		if err == nil {
			if volume.Scope != scope {
				return rt.OperationReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
			}
			volumeUncertain = volume.Receipt == nil && volume.Refusal == ""
		}
	}
	receipt, err := a.QueryOperation(ctx, id)
	if volumeUncertain {
		return rt.OperationReceipt{}, uncertain()
	}
	if retained {
		if entry.Refusal != "" && nativeNotFound(err) {
			return rt.OperationReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeNotFound}
		}
		if err != nil || !entry.Scope.verifies(id, receipt) {
			return rt.OperationReceipt{}, uncertain()
		}
		if receipt.Revision > entry.Revision {
			if err := s.journal.remember(ctx, id, submitStep, receipt); err != nil {
				return rt.OperationReceipt{}, uncertain()
			}
		}
	}
	if !retained && errors.Is(err, rt.ErrNotFound) && !nativeNotFound(err) {
		return rt.OperationReceipt{}, uncertain()
	}
	return receipt, err
}

func nativeNotFound(err error) bool {
	var fault *rt.Error
	return errors.As(err, &fault) && errors.Is(fault, rt.ErrNotFound) && fault.NativeCode == "E_NOT_FOUND"
}

func nativeRefused(code string) error {
	return &nodeproto.Failure{Code: nodeproto.CodeNativeRefused, NativeCode: code}
}

func (s *Server) reconcileKnown(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.ReconcileRequest) (nodeproto.ReconcileResult, error) {
	if len(in.Bindings)+len(in.Operations) > nodeproto.ReconcileLimit {
		return nodeproto.ReconcileResult{}, rt.ErrInvalid
	}
	out := nodeproto.ReconcileResult{Coverage: nodeproto.KnownOnly, Operations: []nodeproto.KnownOperation{}, Bindings: []nodeproto.KnownBinding{}}
	limit := nodeproto.ReconcileLimit - len(in.Bindings)
	var ids []string
	if !in.KnownIDsOnly {
		if in.JournalAfter != "" && !nodeproto.ValidID(in.JournalAfter) {
			return out, rt.ErrInvalid
		}
		room := limit - len(in.Operations)
		found, err := s.journal.operationIDs(ctx, scope, in.JournalAfter, room+1)
		if err != nil {
			return out, err
		}
		out.JournalLimited = len(found) > room
		ids = found[:min(room, len(found))]
		if out.JournalLimited && len(ids) > 0 {
			out.NextJournalAfter = ids[len(ids)-1]
		}
	}
	// Central-supplied IDs take priority over journal discoveries.
	seen := make(map[string]bool, limit)
	for _, id := range append(append([]string{}, in.Operations...), ids...) {
		if seen[id] || len(out.Operations) == limit {
			continue
		}
		if ctx.Err() != nil {
			return nodeproto.ReconcileResult{}, ctx.Err()
		}
		seen[id] = true
		receipt, err := s.queryOperation(ctx, scope, route, id)
		item := nodeproto.KnownOperation{OperationID: id}
		if err != nil {
			item.Issue = nodeproto.FailureCode(err)
		} else {
			item.Receipt = &receipt
		}
		out.Operations = append(out.Operations, item)
	}
	slices.SortFunc(out.Operations, func(a, b nodeproto.KnownOperation) int { return strings.Compare(a.OperationID, b.OperationID) })
	for _, name := range in.Bindings {
		if ctx.Err() != nil {
			return nodeproto.ReconcileResult{}, ctx.Err()
		}
		var binding rt.LaunchBinding
		var err error
		if route.Worker.Socket != "" {
			if err = smolvm.ValidateName(name); err == nil {
				instance := nodeproto.ManagedInstanceID(scope.LocalInstanceID, name)
				binding, err = route.Worker.QueryInstanceBinding(ctx, instance)
			}
		} else {
			binding, err = discoverBinding(ctx, route, name)
		}
		item := nodeproto.KnownBinding{Name: name}
		if err != nil {
			item.Issue = nodeproto.FailureCode(err)
		} else {
			item.Binding = &binding
		}
		out.Bindings = append(out.Bindings, item)
	}
	return out, nil
}

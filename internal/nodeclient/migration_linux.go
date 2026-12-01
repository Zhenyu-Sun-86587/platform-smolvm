package nodeclient

import (
	"context"
	"errors"
	"slices"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

// MigrationControl uses independent authenticated source and target sessions.
type MigrationControl struct {
	Source, Target *Adapter
}

func (a *Adapter) MigrationPair(target rt.Adapter) rt.MigrationControl {
	remote, ok := target.(*Adapter)
	if !ok {
		return nil
	}
	return MigrationControl{Source: a, Target: remote}
}

// MigrationStep observes a single endpoint, including committed retries whose
// original source is no longer reachable. Preparation still uses MigrationPair.
func (a *Adapter) MigrationStep(ctx context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	if in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationPrewarmTarget || in.Step == rt.MigrationPrecopyTarget || in.Endpoint().WorkerID != a.client.authority.WorkerID {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	return (MigrationControl{Source: a, Target: a}).MigrationStep(ctx, in)
}

func migrationWire(in rt.MigrationStepRequest) nodeproto.MigrationStep {
	return nodeproto.MigrationStep{Request: in, TicketDigest: in.Ticket.Digest()}
}

func (m MigrationControl) MigrationStep(ctx context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	if m.Source == nil || m.Target == nil {
		return rt.MigrationReceipt{}, rt.ErrUnsupported
	}
	wire := migrationWire(in)
	if !wire.Valid() {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	if in.Step == rt.MigrationInspectSource {
		for _, peer := range []*Adapter{m.Source, m.Target} {
			hello, err := peer.client.Handshake(ctx)
			if err != nil {
				return rt.MigrationReceipt{}, err
			}
			if !hello.DirectMigration {
				return rt.MigrationReceipt{}, &rt.Error{Code: "NOT_SUPPORTED",
					Message: "Node does not support direct migration", Cause: rt.ErrUnsupported}
			}
		}
	}
	if in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationPrewarmTarget {
		ready, err := call[nodeproto.MigrationStep, nodeproto.MigrationStepResult](ctx, m.Target, nodeproto.MigrationStepPath, wire)
		if err == nil && ready.Fault == nil && in.Matches(ready.Value) {
			return ready.Value, nil
		}
		if err != nil {
			return rt.MigrationReceipt{}, err
		}
		if ready.Fault == nil || ready.Fault.Code != "E_MIGRATION_TRANSFER_REQUIRED" {
			if ready.Fault != nil {
				return rt.MigrationReceipt{}, migrationFault(ready.Fault)
			}
			return rt.MigrationReceipt{}, rt.ErrConflict
		}
		receipt, err := migrationSend[rt.MigrationReceipt](ctx, m, wire, 0, 0, ready.Reuse)
		if err == nil && !in.Matches(receipt) {
			err = rt.ErrConflict
		}
		return receipt, err
	}
	side := m.Source
	if in.Endpoint() == in.Ticket.Target {
		side = m.Target
	}
	out, err := call[nodeproto.MigrationStep, nodeproto.WorkerResult[rt.MigrationReceipt]](ctx, side, nodeproto.MigrationStepPath, wire)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	if out.Fault != nil {
		return rt.MigrationReceipt{}, migrationFault(out.Fault)
	}
	if !in.Matches(out.Value) {
		return rt.MigrationReceipt{}, rt.ErrConflict
	}
	return out.Value, nil
}

func (m MigrationControl) CanPrewarmMigration(root string) bool {
	return slices.Contains(m.Source.routeInfo().MigrationPrewarmRoots, root) &&
		slices.Contains(m.Target.routeInfo().MigrationPrewarmRoots, root)
}

func migrationSend[Out any](ctx context.Context, m MigrationControl, step nodeproto.MigrationStep,
	round uint32, maxBytes uint64, reuse *nodeproto.MigrationReuseOffer) (Out, error) {
	var zero Out
	source, target := m.Source.client, m.Target.client
	permit, err := call[nodeproto.MigrationPermitRequest, nodeproto.MigrationPermit](ctx, m.Target, nodeproto.MigrationPermitPath,
		nodeproto.MigrationPermitRequest{Step: step, Source: source.authority, SourcePin: source.pin, Round: round})
	if err != nil {
		return zero, err
	}
	in := nodeproto.MigrationSend{Step: step, Target: target.authority, TargetPin: target.pin,
		Origin: target.endpoint, ServerName: target.serverName, Permit: permit,
		Round: round, MaxBytes: maxBytes, Reuse: reuse}
	if boot := source.migrationBootID(); boot != "" && boot == target.migrationBootID() {
		in.Socket = permit.Socket
	}
	result, err := call[nodeproto.MigrationSend, nodeproto.WorkerResult[Out]](ctx, m.Source, nodeproto.MigrationSendPath, in)
	if err != nil {
		return zero, err
	}
	if result.Fault != nil {
		return zero, migrationFault(result.Fault)
	}
	return result.Value, nil
}

func migrationFault(fault *wc.Fault) error {
	switch fault.Code {
	case "E_OVERLAY_UNAVAILABLE":
		return &rt.Error{Code: "MIGRATION_ROUTE_DOMAIN_UNAVAILABLE", Message: fault.Message, Cause: rt.ErrUnsupported}
	case "E_CAPABILITY_UNSUPPORTED", "E_BUNDLE_UNAVAILABLE":
		return errors.Join(rt.ErrUnsupported, fault)
	case "E_INVALID_REQUEST", "E_BACKUP_CLOSURE_INVALID":
		return errors.Join(rt.ErrInvalid, fault)
	default:
		return fault
	}
}

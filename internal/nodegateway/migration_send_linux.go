package nodegateway

import (
	"context"
	"encoding/json"
	"errors"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) sendMigration(ctx context.Context, scope nodeproto.Route, route Route, plan nodeproto.MigrationSend) (json.RawMessage, error) {
	request := plan.Step.Request
	ticket := request.Ticket
	step := rt.MigrationHoldSource
	if plan.Round > 0 || request.Step == rt.MigrationPrewarmTarget {
		step = rt.MigrationInspectSource
	}
	source := nodeproto.MigrationStep{TicketDigest: plan.Step.TicketDigest, Request: rt.MigrationStepRequest{
		Ticket: ticket, Step: step, Hold: request.Hold, Network: request.Network,
	}}
	if err := s.migrationScope(scope, route, source); err != nil {
		return nil, err
	}
	target := request.Endpoint()
	if !plan.Step.Valid() || target != ticket.Target || plan.Target.WorkerID != target.WorkerID ||
		plan.Target.ControlEpoch != s.authority.ControlEpoch || plan.Target.ControllerID != s.authority.ControllerID ||
		!nodeproto.ValidID(plan.Permit.Session) ||
		request.Decision != nil || request.Hold == nil {
		return nil, rt.ErrInvalid
	}
	peer, err := migrationPeerClient(plan, s.migrationTLS)
	if err != nil {
		return nil, err
	}
	if plan.Round > 0 {
		if request.Step != rt.MigrationPreflightTarget || ticket.Mode != rt.MigrationLive {
			return nil, rt.ErrInvalid
		}
		body, err := openMigrationPrecopyRound(ctx, route, nodeproto.MigrationPrecopyRoundRequest{
			Step: source, Round: plan.Round, MaxBytes: plan.MaxBytes,
		})
		if err != nil {
			result, e := workerResult(nodeproto.MigrationPrecopyRoundSummary{}, err)
			if e != nil {
				return nil, e
			}
			return json.Marshal(result)
		}
		defer body.Close()
		stop := context.AfterFunc(ctx, func() { _ = body.Close() })
		defer stop()
		return sendMigrationData(ctx, peer, plan, nodeproto.MigrationPrecopyReceivePath,
			nodeproto.MigrationPrecopyRoundRequest{Step: plan.Step, Round: plan.Round}, body)
	}
	if request.Step != rt.MigrationPrepareTarget && request.Step != rt.MigrationPrewarmTarget {
		return nil, rt.ErrInvalid
	}
	bundle, err := route.LoadManifest()
	if err != nil {
		return nil, err
	}
	send := func(roots []string, fullRAM bool) (json.RawMessage, error) {
		input := migrationWorkerRequest{MigrationStep: source, BundleManifest: bundle}
		body, digest, err := route.Worker.OpenMigrationStream(ctx, input, roots, ticket.ID, fullRAM)
		if err != nil {
			result, err := workerResult(rt.MigrationReceipt{}, err)
			if err != nil {
				return nil, err
			}
			return json.Marshal(result)
		}
		defer body.Close()
		if !nodeproto.ValidDigest(digest) {
			return nil, rt.ErrConflict
		}
		return sendMigrationData(ctx, peer, plan, nodeproto.MigrationReceivePath,
			nodeproto.MigrationReceive{Step: plan.Step, WorkerManifestDigest: digest}, body)
	}
	result, err := send(plan.Roots, false)
	var failure *nodeproto.Failure
	if errors.As(err, &failure) {
		liveCut := ticket.Mode == rt.MigrationLive && request.Step == rt.MigrationPrepareTarget
		if (liveCut && failure.Code == nodeproto.CodeMigrationPrecopyUnavailable) || (len(plan.Roots) > 0 && failure.Code == nodeproto.CodeMigrationRootUnavailable) {
			return send(nil, liveCut)
		}
	}
	return result, err
}

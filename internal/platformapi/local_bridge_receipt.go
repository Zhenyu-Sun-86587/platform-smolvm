package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type guestBridgeReceipt struct {
	bridgeStatus
	wireID      string
	digest      string
	resultError string
}

func readGuestBridgeReceipt(ctx context.Context, s *Server, peer auth.AttestedGuestContext, caller auth.GuestPrincipal,
	sourceScope, requestID string) (guestBridgeReceipt, error) {
	receipt := guestBridgeReceipt{bridgeStatus: bridgeStatus{RequestID: requestID, GrantID: caller.GrantID}}
	var expires int64
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT wire_id,request_digest,device_id,source_device_id,request_type,expires_at,state,result_error
		FROM guest_local_bridge_receipts WHERE grant_id=? AND grant_revision=? AND binding_id=?
		AND binding_generation=? AND execution_epoch=? AND source_scope=? AND request_id=?`,
		caller.GrantID, caller.Revision, peer.BindingID, peer.Generation, peer.ExecutionEpoch, sourceScope, requestID).
		Scan(&receipt.wireID, &receipt.digest, &receipt.DeviceID, &receipt.SourceDeviceID, &receipt.Type, &expires, &receipt.State, &receipt.resultError)
	if errors.Is(err, sql.ErrNoRows) {
		err = registry.ErrNotFound
	}
	receipt.ExpiresAt = time.Unix(0, expires).UTC()
	return receipt, err
}

func insertGuestBridgeReceipt(ctx context.Context, tx *sql.Tx, peer auth.AttestedGuestContext, caller auth.GuestPrincipal,
	sourceScope string, receipt guestBridgeReceipt) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM guest_local_bridge_receipts WHERE retain_until<=?`, time.Now().UnixMilli()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO guest_local_bridge_receipts
		(grant_id,grant_revision,binding_id,binding_generation,execution_epoch,source_scope,request_id,
			wire_id,request_digest,device_id,source_device_id,request_type,expires_at,retain_until)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,(SELECT expires_at FROM guest_grants WHERE id=?)+?)`,
		caller.GrantID, caller.Revision, peer.BindingID, peer.Generation, peer.ExecutionEpoch, sourceScope, receipt.RequestID,
		receipt.wireID, receipt.digest, receipt.DeviceID, receipt.SourceDeviceID, receipt.Type, receipt.ExpiresAt.UnixNano(),
		caller.GrantID, bridgeReplayTime.Milliseconds())
	return err
}

func (receipt guestBridgeReceipt) delivered(ctx context.Context, s *Server) error {
	_, err := s.DB.DB().ExecContext(ctx, `UPDATE guest_local_bridge_receipts SET state='delivered'
		WHERE wire_id=? AND state='queued'`, receipt.wireID)
	return err
}

func bridgeResultErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var failure *lifecycle.Failure
	if errors.As(err, &failure) {
		return failure.Code
	}
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return "UNAUTHENTICATED"
	case errors.Is(err, auth.ErrForbidden):
		return "PERMISSION_DENIED"
	default:
		return "BRIDGE_RESULT_UNAVAILABLE"
	}
}

func (receipt guestBridgeReceipt) complete(ctx context.Context, s *Server, outcome error) error {
	_, err := s.DB.DB().ExecContext(ctx, `UPDATE guest_local_bridge_receipts SET state='complete',result_error=?
		WHERE wire_id=? AND state<>'complete'`, bridgeResultErrorCode(outcome), receipt.wireID)
	return err
}

func (receipt guestBridgeReceipt) unavailable() error {
	switch receipt.resultError {
	case "UNAUTHENTICATED":
		return auth.ErrUnauthenticated
	case "PERMISSION_DENIED":
		return auth.ErrForbidden
	}
	if message := bridgeClientErrors[receipt.resultError]; message != "" {
		return bridgeFailure(receipt.resultError, message)
	}
	if receipt.resultError != "" && receipt.resultError != "BRIDGE_RESULT_UNAVAILABLE" {
		return bridgeFailure(receipt.resultError, "the original bridge request ended before a readable result was stored")
	}
	return bridgeFailure("BRIDGE_RESULT_UNAVAILABLE", "the original bridge request is recorded but its result spool is unavailable")
}

package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/localbrowser"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const (
	guestBridgePath        = "/v1/guest/local-bridge"
	guestBridgeProofHeader = "X-Sandbox-Bridge-Source-Proof"
)

type guestBridgeSourceResolver func(*http.Request, auth.AttestedGuestContext) (bridgeSource, func(context.Context) error, error)

type guestBridgeAccess struct {
	caller           auth.GuestPrincipal
	source           bridgeSource
	sourceScope      string
	currentClipboard bool
	fenceSource      func(context.Context) error
}

func (s *Server) guestLocalBridgeRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier, resolve guestBridgeSourceResolver) {
	handler := func(run func(http.ResponseWriter, *http.Request, string, guestBridgeAccess) error) http.HandlerFunc {
		return guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			if s.bridge == nil {
				return bridgeFailure("BRIDGE_DISABLED", "local bridge is unavailable")
			}
			if r.URL.RawQuery != "" || r.URL.ForceQuery {
				return registry.ErrInvalid
			}
			access, err := s.guestBridgeAccess(r, peer, secret, resolve)
			if err != nil {
				return err
			}
			return run(w, r, secret, access)
		})
	}
	mux.HandleFunc("GET "+guestBridgePath+"/devices", handler(func(w http.ResponseWriter, r *http.Request, _ string, access guestBridgeAccess) error {
		devices, err := s.bridge.devicesForOwner(r.Context(), s, access.caller.OwnerID)
		if err != nil {
			return err
		}
		defaultDevice := access.source.DeviceID
		if defaultDevice == "" {
			defaultDevice = bridgeDefaultDevice(devices, "")
		}
		for i := range devices {
			devices[i].CredentialID = ""
		}
		return bridgeWriteDevices(w, devices, defaultDevice, access.source.DeviceID)
	}))
	mux.HandleFunc("GET "+guestBridgePath+"/browser/{device}", handler(func(w http.ResponseWriter, r *http.Request, secret string, access guestBridgeAccess) error {
		return s.connectGuestBrowser(w, r, peer, verify, secret, access)
	}))
	mux.HandleFunc("POST "+guestBridgePath+"/requests", handler(func(w http.ResponseWriter, r *http.Request, secret string, access guestBridgeAccess) error {
		return s.submitGuestBridge(w, r, peer, secret, access)
	}))
	mux.HandleFunc("GET "+guestBridgePath+"/requests/{request}", handler(func(w http.ResponseWriter, r *http.Request, secret string, access guestBridgeAccess) error {
		return s.getGuestBridge(w, r, peer, secret, access, verify, false)
	}))
	mux.HandleFunc("GET "+guestBridgePath+"/requests/{request}/receipt", handler(func(w http.ResponseWriter, r *http.Request, secret string, access guestBridgeAccess) error {
		return s.getGuestBridge(w, r, peer, secret, access, verify, true)
	}))
}

func (s *Server) guestBridgeAccess(r *http.Request, peer auth.AttestedGuestContext, secret string, resolve guestBridgeSourceResolver) (guestBridgeAccess, error) {
	ctx := r.Context()
	caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestLocalBridge, peer.MachineID)
	if err != nil {
		return guestBridgeAccess{}, err
	}
	access := guestBridgeAccess{caller: caller}
	proofs := r.Header.Values(guestBridgeProofHeader)
	if len(proofs) > 1 || len(proofs) == 1 && (proofs[0] == "" || resolve == nil) {
		return guestBridgeAccess{}, auth.ErrForbidden
	}
	if resolve != nil {
		access.source, access.fenceSource, err = resolve(r, peer)
		if err != nil {
			return guestBridgeAccess{}, err
		}
	}
	if len(proofs) == 1 {
		access.sourceScope = bridgeDigest([]byte(proofs[0]))
		access.currentClipboard = strings.HasPrefix(proofs[0], string(bridgeSSHStream)+".")
	}
	if err := checkBridgeSource(ctx, s, caller.OwnerID, access.source); err != nil {
		return guestBridgeAccess{}, err
	}
	return access, nil
}

func bridgeDigest(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func (s *Server) submitGuestBridge(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string, access guestBridgeAccess) error {
	var input bridgeInput
	if err := enrollmentJSON(w, r, &input, 4096); err != nil {
		return err
	}
	input.ExpiresAt = input.ExpiresAt.UTC()
	if err := bridgeValidate(input); err != nil {
		return err
	}
	if input.Type == localbrowser.Capability {
		return registry.ErrInvalid
	}
	if input.Type == bridgeCurrentPNG {
		if !access.currentClipboard || access.source.DeviceID == "" ||
			(input.Device != "" && input.Device != access.source.DeviceID) {
			return auth.ErrForbidden
		}
		input.Device = access.source.DeviceID
	}
	status, err := s.queueGuestBridge(r.Context(), peer, secret, access, input)
	if err != nil {
		return err
	}
	w.Header().Set("Location", guestBridgePath+"/requests/"+status.RequestID)
	return write(w, http.StatusAccepted, status)
}

func (s *Server) queueGuestBridge(ctx context.Context, peer auth.AttestedGuestContext, secret string, access guestBridgeAccess,
	input bridgeInput) (bridgeStatus, error) {
	b, caller := s.bridge, access.caller
	digest := bridgeDigest(lifecycle.JSON(input))
	receiptType := input.Type
	if receiptType == bridgeCurrentPNG {
		// The persisted result format is still PNG. Only the device request
		// distinguishes a fresh clipboard read from a stored publication.
		receiptType = "clipboard_png"
	}
	devices, err := b.devicesForOwner(ctx, s, caller.OwnerID)
	if err != nil {
		return bridgeStatus{}, err
	}
	limits, err := caller.Limits()
	if err != nil {
		return bridgeStatus{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	old, err := readGuestBridgeReceipt(ctx, s, peer, caller, access.sourceScope, input.RequestID)
	if err == nil {
		if old.digest != digest {
			return bridgeStatus{}, registry.ErrIdempotency
		}
		return b.guestReceiptStatusLocked(caller.OwnerID, old), nil
	}
	if !errors.Is(err, registry.ErrNotFound) {
		return bridgeStatus{}, err
	}
	wireID, err := registry.NewID("br_")
	if err != nil {
		return bridgeStatus{}, err
	}
	fence := func(current context.Context) error {
		if access.fenceSource != nil {
			if err := access.fenceSource(current); err != nil {
				return err
			}
		}
		return s.checkGuestBridgeExecution(current, peer, caller)
	}
	status, err := b.queueLocked(bridgeRequestKey{owner: caller.OwnerID, id: wireID}, input, auth.Principal{ID: caller.OwnerID},
		access.source, devices, fence, func(item *bridgeRequest) error {
			receipt := guestBridgeReceipt{
				bridgeStatus: bridgeStatus{
					RequestID: input.RequestID, DeviceID: item.delivery.DeviceID, SourceDeviceID: access.source.DeviceID,
					Type: receiptType, ExpiresAt: input.ExpiresAt, State: "queued", GrantID: caller.GrantID,
				},
				wireID: wireID, digest: digest,
			}
			_, release, err := s.Auth.BeginGuestCall(ctx, peer, secret, auth.GuestLocalBridge, peer.MachineID,
				time.Until(input.ExpiresAt), 0, func(tx *sql.Tx, admitted auth.GuestPrincipal) error {
					if admitted != caller {
						return auth.ErrForbidden
					}
					return insertGuestBridgeReceipt(ctx, tx, peer, admitted, access.sourceScope, receipt)
				})
			if err != nil {
				return err
			}
			item.receipt = &receipt
			item.maxResultBytes = limits.BridgeResultBytes
			item.release = sync.OnceFunc(release)
			return nil
		})
	status.Type = receiptType
	return status, err
}

func (s *Server) checkGuestBridgeExecution(ctx context.Context, peer auth.AttestedGuestContext, caller auth.GuestPrincipal) error {
	if err := s.Auth.CheckGuestBridgeGrant(ctx, peer, caller); err != nil {
		return err
	}
	binding, err := s.DB.GetBinding(ctx, peer.BindingID)
	if err != nil {
		return err
	}
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return err
	}
	control, ok := adapter.(interface {
		NativeInventory(context.Context, rt.ExecutionRef) (rt.NativeInventory, error)
	})
	if !ok {
		return bridgeFailure("BRIDGE_EXECUTION_UNAVAILABLE", "the source execution lacks Worker proof")
	}
	proof, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	ref := rt.ExecutionRef{InstanceID: peer.RuntimeObjectID, IncarnationID: peer.IncarnationID, ExecutionEpoch: peer.ExecutionEpoch}
	observation, err := control.NativeInventory(proof, ref)
	if errors.Is(err, rt.ErrNotFound) || err == nil && (observation.Execution.ExecutionRef != ref ||
		observation.Execution.Phase != "registered" || observation.Inventory.SourceDisposition != "RUNNING") {
		return bridgeFailure("BRIDGE_EXECUTION_CHANGED", "the original Guest execution is no longer running")
	}
	if err != nil {
		return err
	}
	return s.Auth.CheckGuestBridgeGrant(ctx, peer, caller)
}

func (b *localBridge) guestReceiptStatusLocked(owner string, receipt guestBridgeReceipt) bridgeStatus {
	status := receipt.bridgeStatus
	if !time.Now().Before(receipt.ExpiresAt) {
		status.LastKnownState, status.State = status.State, "expired"
		status.ErrorCode = receipt.resultError
		return status
	}
	if item := b.requests[bridgeRequestKey{owner: owner, id: receipt.wireID}]; item != nil {
		return bridgePending(item)
	}
	status.ErrorCode = receipt.resultError
	if status.ErrorCode == "" {
		status.LastKnownState, status.State = status.State, "unavailable"
		status.ErrorCode = "BRIDGE_RESULT_UNAVAILABLE"
	}
	return status
}

func (s *Server) getGuestBridge(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string,
	access guestBridgeAccess, verify guestVerifier, metadataOnly bool) error {
	id := r.PathValue("request")
	if !bridgeIDPattern.MatchString(id) {
		return registry.ErrInvalid
	}
	ctx, caller, b := r.Context(), access.caller, s.bridge
	receipt, err := readGuestBridgeReceipt(ctx, s, peer, caller, access.sourceScope, id)
	if err != nil {
		return err
	}
	if metadataOnly {
		b.mu.Lock()
		status := b.guestReceiptStatusLocked(caller.OwnerID, receipt)
		b.mu.Unlock()
		return write(w, http.StatusOK, status)
	}
	checkAccess := func(current context.Context) error {
		if _, err := verify(r.WithContext(current)); err != nil {
			return err
		}
		if err := s.Auth.CheckGuestGrant(current, peer, secret, caller); err != nil {
			return err
		}
		if access.fenceSource != nil {
			if err := access.fenceSource(current); err != nil {
				return err
			}
		}
		return checkBridgeSource(current, s, caller.OwnerID, access.source)
	}
	poll, stop := context.WithTimeout(ctx, bridgePollTime)
	defer stop()
	call, cancel := watchGuestAuthority(ctx, checkAccess)
	defer cancel(nil)
	key := bridgeRequestKey{owner: caller.OwnerID, id: receipt.wireID}
	for {
		b.mu.Lock()
		item := b.requests[key]
		switch {
		case !time.Now().Before(receipt.ExpiresAt):
			b.mu.Unlock()
			return bridgeExpired()
		case item == nil:
			b.mu.Unlock()
			return receipt.unavailable()
		case item.result != nil:
			result := item.result
			result.readers++
			b.mu.Unlock()
			defer func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				result.readers--
				if !time.Now().Before(item.delivery.ExpiresAt) {
					b.expireResultLocked(result)
				}
			}()
			if err := b.checkRequest(call, s, item); err != nil {
				return err
			}
			if err := checkAccess(call); err != nil {
				return err
			}
			stream, stopStream := watchGuestAuthority(call, func(current context.Context) error {
				return b.checkTarget(current, s, item)
			})
			defer stopStream(nil)
			return bridgeWriteResult(stream, w, item.delivery, result)
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-call.Done():
			if ctx.Err() != nil {
				return nil
			}
			return context.Cause(call)
		case <-poll.Done():
			if ctx.Err() != nil {
				return nil
			}
			if err := checkAccess(call); err != nil {
				return err
			}
			b.mu.Lock()
			status := b.guestReceiptStatusLocked(caller.OwnerID, receipt)
			b.mu.Unlock()
			return write(w, http.StatusAccepted, status)
		}
	}
}

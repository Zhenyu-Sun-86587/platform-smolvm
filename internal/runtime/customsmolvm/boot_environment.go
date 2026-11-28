package customsmolvm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	rt "sandbox-platform/internal/runtime"
)

const bootEnvironmentPath = extensionPath + "/boot-environment"

var _ rt.BootEnvironmentLauncher = (*Adapter)(nil)
var _ rt.MigrationBootEnvironmentLauncher = (*Adapter)(nil)

func (a *Adapter) SubmitLaunchEnvironment(ctx context.Context, request rt.LaunchSubmission, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	body, err := json.Marshal(struct {
		Launch      rt.LaunchSubmission       `json:"launch"`
		Environment rt.BootEnvironmentAttempt `json:"environment"`
		Nonce       string                    `json:"nonce"`
		Values      map[string]string         `json:"values"`
	}{request, attempt, nonce, values})
	if err != nil {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	defer clear(body)
	return a.submitLaunch(ctx, request, bootEnvironmentPath, body)
}

func bootEnvironmentSubmitError(err error) error {
	var fault *rt.Error
	if errors.As(err, &fault) && (fault.Status == http.StatusNotFound && fault.NativeCode == "" ||
		fault.Status == http.StatusMethodNotAllowed || fault.NativeCode == "E_BOOT_ENVIRONMENT_UNSUPPORTED") {
		return rt.BootEnvironmentUnavailable()
	}
	return err
}

func verifyBootEnvironment(ctx context.Context, endpoint *http.Client) error {
	var proof struct {
		ContractVersion int `json:"contract_version"`
	}
	if err := get(ctx, endpoint, bootEnvironmentPath, &proof); err != nil {
		return bootEnvironmentSubmitError(err)
	}
	if proof.ContractVersion != 1 {
		return rt.BootEnvironmentUnavailable()
	}
	return nil
}

func (a *Adapter) CheckMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket) error {
	if ticket.Mode != rt.MigrationCold || ticket.Target.BundleDigest != a.route.Bundle {
		return rt.ErrInvalid
	}
	endpoint, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer endpoint.CloseIdleConnections()
	var proof struct {
		MigrationContractVersion int `json:"migration_contract_version"`
	}
	if err := get(ctx, endpoint, bootEnvironmentPath, &proof); err != nil {
		return bootEnvironmentSubmitError(err)
	}
	if proof.MigrationContractVersion != 1 {
		return rt.BootEnvironmentUnavailable()
	}
	return nil
}

func (a *Adapter) SubmitMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	if ticket.Mode != rt.MigrationCold || ticket.Target.BundleDigest != a.route.Bundle {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	slot := ticket.BootDelivery()
	body, err := json.Marshal(struct {
		Migration   rt.MigrationBootDelivery  `json:"migration"`
		Environment rt.BootEnvironmentAttempt `json:"environment"`
		Nonce       string                    `json:"nonce"`
		Values      map[string]string         `json:"values"`
	}{slot, attempt, nonce, values})
	if err != nil {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	defer clear(body)
	endpoint, _, err := a.connect(ctx)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	defer endpoint.CloseIdleConnections()
	var receipt rt.OperationReceipt
	if err := exchange(ctx, endpoint, http.MethodPost, bootEnvironmentPath, body, &receipt); err != nil {
		return rt.OperationReceipt{}, bootEnvironmentSubmitError(err)
	}
	if !slot.Matches(ticket, receipt, attempt) {
		return rt.OperationReceipt{}, rt.ErrUncertain
	}
	return receipt, nil
}

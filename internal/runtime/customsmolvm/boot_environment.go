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

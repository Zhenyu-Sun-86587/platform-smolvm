package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/buildinfo"
	"sandbox-platform/internal/clientpair"
)

type deviceProfile struct {
	DeviceID            string     `json:"device_id,omitempty"`
	CredentialID        string     `json:"credential_id,omitempty"`
	CredentialExpiresAt *time.Time `json:"credential_expires_at,omitempty"`
}

type loginDevice struct {
	Username     string    `json:"-"`
	ID           string    `json:"device_id"`
	CredentialID string    `json:"credential_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type deviceLoginTransport struct {
	base *url.URL
	http *http.Client
}

const deviceLoginPath = "/v1/auth/device-authorizations"

var deviceAuthorizationID = regexp.MustCompile(`^da_[0-9a-f]{32}$`)
var deviceVerificationCode = regexp.MustCompile(`^[A-Z2-7]{5}-[A-Z2-7]{5}$`)

func (t deviceLoginTransport) post(ctx context.Context, path, bearer string, request, dest any) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	endpoint := t.base.JoinPath(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	d := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Error apiErrorDetail `json:"error"`
		}
		_ = d.Decode(&envelope)
		return &apiError{Status: resp.StatusCode, Detail: envelope.Error}
	}
	return d.Decode(dest)
}

func (c *client) promptDeviceLoginOrigin(cmd *cobra.Command) error {
	input, output, interactive := commandTerminal(cmd)
	if c.explicitOrigin || !interactive || c.jsonOutput {
		return nil
	}
	editor := newLineEditor(cmd.Context(), input, output)
	value, err := editor.read("Platform URL [" + c.origin + "]: ")
	if err != nil {
		return err
	}
	if value = strings.TrimSpace(value); value != "" {
		c.origin = value
		c.explicitOrigin = true
	}
	return nil
}

func (c *client) browserLogin(cmd *cobra.Command, open bool, previousToken string) (deviceProfile, error) {
	base, err := platformOrigin(c.origin)
	if err != nil {
		return deviceProfile{}, err
	}
	httpClient, err := platformHTTPClient(base, c.caFile, c.certSHA256)
	if err != nil {
		return deviceProfile{}, err
	}
	defer httpClient.CloseIdleConnections()

	label, err := c.registrationDeviceLabel()
	if err != nil {
		return deviceProfile{}, err
	}
	result, secret, err := (deviceLoginTransport{base, httpClient}).exchange(cmd.Context(), label, previousToken, func(uri, code string) {
		c.loginBanner(cmd)
		if open && openLoginBrowser(cmd.Context(), uri) {
			fmt.Fprintln(cmd.ErrOrStderr(), "Opened your browser to sign in. If nothing appeared, use this URL:")
		} else {
			fmt.Fprintln(cmd.ErrOrStderr(), "Open this URL in your browser to sign in:")
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "\n  %s\n\nConfirmation code: %s\n", uri, code)
	})
	if err != nil {
		return deviceProfile{}, err
	}
	c.token, c.username = secret, result.Username
	return deviceProfile{result.ID, result.CredentialID, &result.ExpiresAt}, nil
}

func deviceLabel() string {
	label, _ := os.Hostname()
	label = strings.TrimSpace(label)
	if label == "" || len(label) > 120 {
		label = brand.Command
	}
	return label
}

func (c *client) registrationDeviceLabel() (string, error) {
	settings, err := c.readDaemonSettings()
	return cmp.Or(settings.DeviceName, deviceLabel()), err
}

func (t deviceLoginTransport) exchange(ctx context.Context, label, currentToken string, show func(string, string)) (loginDevice, string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return loginDevice{}, "", err
	}
	proof := base64.RawURLEncoding.EncodeToString(random[:])
	digest := sha256.Sum256([]byte(proof))
	start := struct {
		Label             string `json:"label"`
		Platform          string `json:"platform"`
		ClientVersion     string `json:"client_version"`
		ExchangeChallenge string `json:"exchange_challenge"`
	}{label, runtime.GOOS + "/" + runtime.GOARCH, buildinfo.Version, hex.EncodeToString(digest[:])}
	var request struct {
		ID           string `json:"authorization_id"`
		URI          string `json:"verification_uri"`
		Code         string `json:"user_code"`
		PollInterval int    `json:"poll_interval_seconds"`
	}
	startCtx, cancelStart := context.WithTimeout(ctx, 15*time.Second)
	err := t.post(startCtx, deviceLoginPath, currentToken, start, &request)
	cancelStart()
	var failure *apiError
	if currentToken != "" && errors.As(err, &failure) && failure.Status == http.StatusUnauthorized {
		// An expired or revoked profile credential needs a new enrollment.
		startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = t.post(startCtx, deviceLoginPath, "", start, &request)
		cancel()
	}
	if err != nil {
		return loginDevice{}, "", &deviceStartError{err}
	}

	expected := *t.base
	expected.Path = "/"
	expected.Fragment = "/authorize-device/" + request.ID + "?code=" + request.Code
	if !deviceAuthorizationID.MatchString(request.ID) || !deviceVerificationCode.MatchString(request.Code) ||
		request.URI != expected.String() || request.PollInterval < 1 || request.PollInterval > 30 {
		return loginDevice{}, "", errors.New("invalid Platform device authorization response")
	}

	path := deviceLoginPath + "/" + request.ID
	input := struct {
		Proof string `json:"exchange_proof"`
	}{proof}
	wait, cancelWait := context.WithTimeout(ctx, 10*time.Minute)
	defer cancelWait()
	completed := false
	defer func() {
		if completed || wait.Err() == nil {
			return
		}
		cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		var status struct{}
		_ = t.post(cancelCtx, path+"/cancel", "", input, &status)
	}()
	show(request.URI, request.Code)

	interval := time.Duration(request.PollInterval) * time.Second
	for {
		var status struct {
			State string `json:"state"`
		}
		if err := t.post(wait, path+"/status", "", input, &status); err != nil {
			return loginDevice{}, "", deviceLoginWaitError(wait, err)
		}
		switch status.State {
		case "pending":
			timer := time.NewTimer(interval)
			select {
			case <-timer.C:
			case <-wait.Done():
				timer.Stop()
				return loginDevice{}, "", deviceLoginWaitError(wait, wait.Err())
			}
		case "approved":
			var result struct {
				Device     loginDevice `json:"device"`
				Credential string      `json:"credential"`
				Username   string      `json:"username"`
			}
			if err := t.post(wait, path+"/exchange", "", input, &result); err != nil {
				var failure *apiError
				if errors.As(err, &failure) && failure.Status < 500 {
					return loginDevice{}, "", err
				}
				return loginDevice{}, "", fmt.Errorf("device exchange outcome unknown for %s: %w", request.ID, err)
			}
			if result.Device.ID == "" || result.Device.CredentialID == "" || result.Device.ExpiresAt.IsZero() || !validPlatformToken(result.Credential) {
				return loginDevice{}, "", fmt.Errorf("incomplete device exchange response for %s", request.ID)
			}
			result.Device.Username = result.Username
			completed = true
			return result.Device, result.Credential, nil
		case "denied", "expired", "cancelled", "consumed":
			return loginDevice{}, "", fmt.Errorf("device authorization %s", status.State)
		default:
			return loginDevice{}, "", errors.New("invalid Platform device authorization state")
		}
	}
}

func deviceLoginWaitError(ctx context.Context, err error) error {
	switch ctx.Err() {
	case context.Canceled:
		return errors.New("device authorization cancelled")
	case context.DeadlineExceeded:
		return errors.New("device authorization expired")
	default:
		return err
	}
}

func (c *client) deviceLogout() *cobra.Command {
	var localOnly bool
	cmd := sub("logout", "Revoke this profile's device credential and remove the local profile", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		dir, err := c.profileDirectory()
		if err != nil {
			return err
		}
		if !localOnly {
			profile, err := c.connectionProfile()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			if err := revokeProfileDevice(ctx, profile.platformClient()); err != nil {
				return fmt.Errorf("%w; to remove the local profile without revoking the device, run %s auth logout --profile %s --local-only", err, brand.Command, c.profileName)
			}
		}
		if err := os.Remove(filepath.Join(dir, "profile.json")); err != nil {
			return err
		}
		result := map[string]any{"profile": c.profileName, "logged_out": true}
		if localOnly {
			result["local_only"] = true
			fmt.Fprintln(cmd.ErrOrStderr(), "Removed the local profile only. Revoke the old device in Web Console → Settings → Devices if it is still active.")
		}
		return c.print(cmd, result)
	})
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "Remove only the local profile; do not revoke the device on the server")
	return cmd
}

func revokeProfileDevice(ctx context.Context, api *client) error {
	var control struct {
		Principal struct {
			DeviceID string `json:"device_id"`
		} `json:"principal"`
	}
	if err := api.get(ctx, "control", &control); err != nil {
		var response *apiError
		if errors.As(err, &response) && response.Status == http.StatusUnauthorized {
			return nil
		}
		return err
	}
	if control.Principal.DeviceID == "" {
		return nil
	}
	path := "devices/" + url.PathEscape(control.Principal.DeviceID)
	var device struct {
		Revision int64 `json:"revision"`
	}
	if err := api.get(ctx, path, &device); err != nil {
		var response *apiError
		if errors.As(err, &response) && response.Status == http.StatusUnauthorized {
			return nil
		}
		return err
	}
	headers, err := api.intent(ctx, device.Revision)
	if err != nil {
		return err
	}
	resp, err := api.request(ctx, http.MethodDelete, path, nil, headers)
	if err != nil {
		return fmt.Errorf("revoke this device: %w", err)
	}
	return resp.Body.Close()
}

type deviceStartError struct{ error }

func (e *deviceStartError) Unwrap() error { return e.error }

func (c *client) redeemPair(ctx context.Context, base *url.URL, token string) (deviceProfile, error) {
	label, err := c.registrationDeviceLabel()
	if err != nil {
		return deviceProfile{}, err
	}
	httpClient, err := platformHTTPClient(base, c.caFile, c.certSHA256)
	if err != nil {
		return deviceProfile{}, err
	}
	defer httpClient.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var result clientpair.Credential
	err = (deviceLoginTransport{base, httpClient}).post(ctx, clientpair.Path+"/redeem", "", map[string]string{
		"pair_token": token, "label": label, "platform": runtime.GOOS + "/" + runtime.GOARCH, "client_version": buildinfo.Version,
	}, &result)
	if err != nil {
		return deviceProfile{}, err
	}
	if result.DeviceID == "" || result.CredentialID == "" || !result.ExpiresAt.After(time.Now()) || !validPlatformToken(result.Token) || result.Username == "" {
		return deviceProfile{}, errors.New("incomplete pair credential response")
	}
	c.token, c.username = result.Token, result.Username
	return deviceProfile{result.DeviceID, result.CredentialID, &result.ExpiresAt}, nil
}

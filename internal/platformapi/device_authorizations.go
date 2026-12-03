package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/clientpair"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const deviceAuthorizationPath = "/v1/auth/device-authorizations"

func (s *Server) deviceAuthorizationRoutes() {
	clientRoute := func(path string, handle func(http.ResponseWriter, *http.Request) error) {
		s.mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if origin := r.Header.Get("Origin"); origin != "" && origin != s.Config.API.PublicOrigin {
				fail(w, r, auth.ErrForbidden)
				return
			}
			if err := handle(w, r); err != nil {
				fail(w, r, err)
			}
		})
	}
	clientRoute(deviceAuthorizationPath, s.startDeviceAuthorization)
	clientRoute(deviceAuthorizationPath+"/{authorization}/status", s.clientDeviceAuthorization(s.Auth.DeviceAuthorizationStatus))
	clientRoute(deviceAuthorizationPath+"/{authorization}/cancel", s.clientDeviceAuthorization(s.Auth.CancelDeviceAuthorization))
	clientRoute(deviceAuthorizationPath+"/{authorization}/exchange", s.exchangeDeviceAuthorization)
	s.route("POST "+deviceAuthorizationPath+"/{authorization}/review", s.reviewDeviceAuthorization)
	s.route("POST "+deviceAuthorizationPath+"/{authorization}/decision", s.decideDeviceAuthorization)

	s.route("POST "+clientpair.Path, s.createClientPairCode)
	clientRoute(clientpair.Path+"/redeem", s.clientPairRedeemer())

	s.route("GET /v1/devices", s.listDevices)
	s.route("GET /v1/devices/{device}", s.getDevice)
	s.route("DELETE /v1/devices/{device}", s.revokeDevice)
}

func (s *Server) startDeviceAuthorization(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		registry.DeviceMetadata
		ExchangeChallenge string `json:"exchange_challenge"`
	}
	if err := enrollmentJSON(w, r, &input, 1024); err != nil {
		return err
	}
	var current auth.Principal
	if r.Header.Get("Authorization") != "" {
		var err error
		current, _, err = s.authenticate(r)
		if err != nil {
			return err
		}
		if current.DeviceID == "" {
			return auth.ErrUnauthenticated
		}
	}
	start, err := s.Auth.StartDeviceAuthorization(r.Context(), input.DeviceMetadata, input.ExchangeChallenge, current)
	if err != nil {
		return err
	}
	target := s.Config.API.PublicOrigin + "/#/authorize-device/" + start.ID + "?code=" + url.QueryEscape(start.UserCode)
	return write(w, http.StatusCreated, struct {
		auth.DeviceAuthorizationStart
		VerificationURI     string `json:"verification_uri"`
		PollIntervalSeconds int    `json:"poll_interval_seconds"`
	}{start, target, 2})
}

type deviceAuthorizationClientAction func(context.Context, string, string) (registry.DeviceAuthorization, error)

type deviceAuthorizationProof struct {
	Proof string `json:"exchange_proof"`
}

func (s *Server) clientDeviceAuthorization(action deviceAuthorizationClientAction) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		var input deviceAuthorizationProof
		if err := enrollmentJSON(w, r, &input, 1024); err != nil {
			return err
		}
		status, err := action(r.Context(), r.PathValue("authorization"), input.Proof)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, status)
	}
}

func (s *Server) exchangeDeviceAuthorization(w http.ResponseWriter, r *http.Request) error {
	var input deviceAuthorizationProof
	if err := enrollmentJSON(w, r, &input, 1024); err != nil {
		return err
	}
	result, err := s.Auth.ExchangeDeviceAuthorization(r.Context(), r.PathValue("authorization"), input.Proof)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, result)
}

func (s *Server) reviewDeviceAuthorization(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if r.Header.Get("Authorization") != "" {
		return auth.ErrForbidden
	}
	var input struct {
		UserCode string `json:"user_code"`
	}
	if err := enrollmentJSON(w, r, &input, 1024); err != nil {
		return err
	}
	status, err := s.Auth.ReviewDeviceAuthorization(r.Context(), p, r.PathValue("authorization"), input.UserCode)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, status)
}

func (s *Server) decideDeviceAuthorization(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if r.Header.Get("Authorization") != "" {
		return auth.ErrForbidden
	}
	var input struct {
		UserCode string `json:"user_code"`
		Decision string `json:"decision"`
	}
	if err := enrollmentJSON(w, r, &input, 1024); err != nil {
		return err
	}
	id := r.PathValue("authorization")
	if _, err := s.Auth.ReviewDeviceAuthorization(r.Context(), p, id, input.UserCode); err != nil {
		return err
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		status, err := s.Auth.DecideDeviceAuthorizationTx(ctx, tx, p, id, input.UserCode, input.Decision)
		return registry.MutationResult{Response: lifecycle.JSON(status)}, err
	})
}

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	devices, err := s.DB.ListDevices(r.Context(), p.ID)
	if err != nil {
		return err
	}
	return list(w, r, devices, func(device registry.Device) string { return device.ID })
}

func (s *Server) getDevice(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	device, err := s.Auth.Device(r.Context(), p, r.PathValue("device"))
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, device)
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	rev, err := revision(r)
	if err != nil {
		return err
	}
	id := r.PathValue("device")
	return s.mutate(w, r, p, nil, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		device, err := s.Auth.RevokeDeviceTx(ctx, tx, p, id, rev)
		return registry.MutationResult{Response: lifecycle.JSON(device)}, err
	})
}

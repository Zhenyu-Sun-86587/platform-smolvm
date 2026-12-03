package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"sandbox-platform/internal/registry"
)

const (
	deviceAuthorizationTTL = 10 * time.Minute
	deviceCredentialTTL    = 90 * 24 * time.Hour
)

type DeviceAuthorizationStart struct {
	registry.DeviceAuthorization
	UserCode string `json:"user_code"`
}

type DeviceExchange struct {
	Device     registry.Device `json:"device"`
	Credential string          `json:"credential"`
	Username   string          `json:"username"`
}

func (s *Service) StartDeviceAuthorization(ctx context.Context, metadata registry.DeviceMetadata, challenge string, current Principal) (DeviceAuthorizationStart, error) {
	if raw, err := hex.DecodeString(challenge); err != nil || len(raw) != 32 || strings.ToLower(challenge) != challenge {
		return DeviceAuthorizationStart{}, registry.ErrInvalid
	}
	if err := validateDeviceMetadata(metadata); err != nil {
		return DeviceAuthorizationStart{}, err
	}
	id, err := registry.NewID("da_")
	if err != nil {
		return DeviceAuthorizationStart{}, err
	}
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return DeviceAuthorizationStart{}, err
	}
	rawCode := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random[:])
	code := rawCode[:5] + "-" + rawCode[5:]

	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (DeviceAuthorizationStart, error) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		a := registry.DeviceAuthorization{
			ID: id, DeviceMetadata: metadata, State: registry.DevicePending, ExpiresAt: now.Add(deviceAuthorizationTTL),
			UserCodeDigest: credentialDigest(code), ExchangeChallenge: challenge,
		}
		if current.CredentialID != "" {
			device, err := registry.ReadDeviceByCredential(ctx, tx, current.ID, current.CredentialID, now)
			if errors.Is(err, registry.ErrNotFound) || err == nil && !device.Enabled {
				return DeviceAuthorizationStart{}, ErrUnauthenticated
			}
			if err != nil {
				return DeviceAuthorizationStart{}, err
			}
			a.ExistingCredentialID = device.CredentialID
		}
		if err := registry.CreateDeviceAuthorizationTx(ctx, tx, a, now); err != nil {
			return DeviceAuthorizationStart{}, err
		}
		return DeviceAuthorizationStart{DeviceAuthorization: a, UserCode: code}, nil
	})
}

func validateDeviceMetadata(metadata registry.DeviceMetadata) error {
	for _, field := range []string{metadata.Label, metadata.Platform, metadata.ClientVersion} {
		if field == "" || len(field) > 120 || strings.TrimSpace(field) != field || strings.ContainsFunc(field, unicode.IsControl) {
			return registry.ErrInvalid
		}
	}
	return nil
}

type deviceQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func requireOwnerBrowserSession(ctx context.Context, q deviceQueryer, p Principal, now time.Time) error {
	if err := p.Authorize(ActionTokens, ""); err != nil {
		return err
	}
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM installation_owner i JOIN principals p ON p.id = i.principal_id
		JOIN credentials c ON c.principal_id = p.id
		WHERE i.singleton = 1 AND p.id = ? AND p.disabled = 0
		AND c.id = ? AND c.kind = 'web_session' AND c.revoked_at IS NULL AND c.expires_at > ?
	)`, p.ID, p.CredentialID, now.UnixMilli()).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrForbidden
	}
	return nil
}

func reviewDeviceAuthorization(ctx context.Context, q deviceQueryer, p Principal, id, code string, now time.Time) (registry.DeviceAuthorization, error) {
	if err := requireOwnerBrowserSession(ctx, q, p, now); err != nil {
		return registry.DeviceAuthorization{}, err
	}
	a, err := registry.ReadDeviceAuthorization(ctx, q, id, now)
	if err != nil {
		return registry.DeviceAuthorization{}, err
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 11 || subtle.ConstantTimeCompare([]byte(a.UserCodeDigest), []byte(credentialDigest(code))) != 1 {
		return registry.DeviceAuthorization{}, registry.ErrNotFound
	}
	return a, nil
}

func (s *Service) ReviewDeviceAuthorization(ctx context.Context, p Principal, id, code string) (registry.DeviceAuthorization, error) {
	return reviewDeviceAuthorization(ctx, s.store.ReadDB(), p, id, code, time.Now())
}

func (s *Service) DecideDeviceAuthorizationTx(ctx context.Context, tx *sql.Tx, p Principal, id, code, decision string) (registry.DeviceAuthorization, error) {
	if decision != registry.DeviceApproved && decision != registry.DeviceDenied {
		return registry.DeviceAuthorization{}, registry.ErrInvalid
	}
	a, err := reviewDeviceAuthorization(ctx, tx, p, id, code, time.Now())
	if err != nil {
		return registry.DeviceAuthorization{}, err
	}
	if a.State == decision {
		return a, nil
	}
	if a.State != registry.DevicePending {
		return registry.DeviceAuthorization{}, deviceAuthorizationConflict(a)
	}
	if err := registry.DecideDeviceAuthorizationTx(ctx, tx, id, decision, p.ID, p.CredentialID); err != nil {
		return registry.DeviceAuthorization{}, err
	}
	a.State = decision
	return a, nil
}

func readClientDeviceAuthorization(ctx context.Context, q deviceQueryer, id, proof string, now time.Time) (registry.DeviceAuthorization, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(proof)
	if err != nil || len(raw) != 32 || len(proof) != base64.RawURLEncoding.EncodedLen(32) {
		return registry.DeviceAuthorization{}, ErrUnauthenticated
	}
	a, err := registry.ReadDeviceAuthorization(ctx, q, id, now)
	if errors.Is(err, registry.ErrNotFound) {
		return registry.DeviceAuthorization{}, ErrUnauthenticated
	}
	if err != nil {
		return registry.DeviceAuthorization{}, err
	}
	if subtle.ConstantTimeCompare([]byte(a.ExchangeChallenge), []byte(credentialDigest(proof))) != 1 {
		return registry.DeviceAuthorization{}, ErrUnauthenticated
	}
	return a, nil
}

func (s *Service) DeviceAuthorizationStatus(ctx context.Context, id, proof string) (registry.DeviceAuthorization, error) {
	return readClientDeviceAuthorization(ctx, s.store.ReadDB(), id, proof, time.Now())
}

func (s *Service) CancelDeviceAuthorization(ctx context.Context, id, proof string) (registry.DeviceAuthorization, error) {
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (registry.DeviceAuthorization, error) {
		a, err := readClientDeviceAuthorization(ctx, tx, id, proof, time.Now())
		if err != nil {
			return registry.DeviceAuthorization{}, err
		}
		if a.State != registry.DevicePending && a.State != registry.DeviceApproved {
			return a, nil
		}
		if err := registry.CancelDeviceAuthorizationTx(ctx, tx, id); err != nil {
			return registry.DeviceAuthorization{}, err
		}
		a.State = registry.DeviceCancelled
		return a, nil
	})
}

func deviceAuthorizationConflict(a registry.DeviceAuthorization) error {
	return fmt.Errorf("%w: device authorization is %s", registry.ErrConflict, a.State)
}

func (s *Service) ExchangeDeviceAuthorization(ctx context.Context, id, proof string) (DeviceExchange, error) {
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (DeviceExchange, error) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		a, err := readClientDeviceAuthorization(ctx, tx, id, proof, now)
		if err != nil {
			return DeviceExchange{}, err
		}
		if a.State != registry.DeviceApproved {
			return DeviceExchange{}, deviceAuthorizationConflict(a)
		}
		return s.issueDeviceCredentialTx(ctx, tx, a, now)
	})
}

func (s *Service) issueDeviceCredentialTx(ctx context.Context, tx *sql.Tx, a registry.DeviceAuthorization, now time.Time) (DeviceExchange, error) {
	var owner Principal
	err := tx.QueryRowContext(ctx, selectOwner+` AND p.disabled = 0`).Scan(&owner.ID, &owner.Username)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner.ID != a.ApproverID {
		return DeviceExchange{}, ErrForbidden
	}
	if err != nil {
		return DeviceExchange{}, err
	}
	var maintenance bool
	if err := tx.QueryRowContext(ctx, `SELECT maintenance FROM meta WHERE id = 1`).Scan(&maintenance); err != nil {
		return DeviceExchange{}, err
	}
	if maintenance {
		return DeviceExchange{}, registry.ErrMaintenance
	}
	owner.Scope = Scope{Access: AccessManage}
	var deviceID string
	if a.ExistingCredentialID == "" {
		deviceID, err = registry.NewID("dev_")
		if err != nil {
			return DeviceExchange{}, err
		}
	} else {
		previous, err := registry.ReadDeviceByCredential(ctx, tx, owner.ID, a.ExistingCredentialID, now)
		if errors.Is(err, registry.ErrNotFound) || err == nil && !previous.Enabled {
			return DeviceExchange{}, fmt.Errorf("%w: device credential changed during reauthorization", registry.ErrConflict)
		}
		if err != nil {
			return DeviceExchange{}, err
		}
		if err := s.RevokeTx(ctx, tx, owner, previous.CredentialID, kindAPIToken, 1); err != nil {
			return DeviceExchange{}, err
		}
		deviceID = previous.ID
	}
	expires := now.Add(deviceCredentialTTL)
	token, secret, err := s.IssueTokenTx(ctx, tx, owner, a.Label, owner.Scope, &expires)
	if err != nil {
		return DeviceExchange{}, err
	}
	if err := registry.AttachDeviceCredentialTx(ctx, tx, a, deviceID, token.ID, now); err != nil {
		return DeviceExchange{}, err
	}
	device, err := registry.ReadDevice(ctx, tx, owner.ID, deviceID, now)
	if err != nil {
		return DeviceExchange{}, err
	}
	return DeviceExchange{Device: device, Credential: secret, Username: owner.Username}, nil
}

func (s *Service) RevokeDeviceTx(ctx context.Context, tx *sql.Tx, p Principal, id string, revision int64) (registry.Device, error) {
	device, err := registry.ReadDevice(ctx, tx, p.ID, id, time.Now())
	if err != nil {
		return registry.Device{}, err
	}
	if device.Revision != revision {
		return registry.Device{}, registry.ErrRevision
	}
	if device.RevokedAt != nil {
		return registry.Device{}, registry.ErrConflict
	}
	if err := s.RevokeTx(ctx, tx, p, device.CredentialID, kindAPIToken, 1); err != nil {
		return registry.Device{}, err
	}
	return registry.ReadDevice(ctx, tx, p.ID, id, time.Now())
}

func (s *Service) Device(ctx context.Context, p Principal, id string) (registry.Device, error) {
	return registry.ReadDevice(ctx, s.store.ReadDB(), p.ID, id, time.Now())
}

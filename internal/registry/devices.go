package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type DeviceMetadata struct {
	Label         string `json:"label"`
	Platform      string `json:"platform"`
	ClientVersion string `json:"client_version"`
}

type DeviceAuthorization struct {
	ID string `json:"authorization_id"`
	DeviceMetadata
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
	DeviceID  string    `json:"device_id,omitempty"`

	UserCodeDigest       string `json:"-"`
	ExchangeChallenge    string `json:"-"`
	ApproverID           string `json:"-"`
	ExistingCredentialID string `json:"-"`
}

type Device struct {
	ID           string `json:"device_id"`
	CredentialID string `json:"credential_id"`
	Revision     int64  `json:"revision"`
	DeviceMetadata
	State        string     `json:"state"`
	Enabled      bool       `json:"enabled"`
	Connected    bool       `json:"connected"`
	Capabilities []string   `json:"capabilities"`
	CreatedAt    time.Time  `json:"created_at"`
	LastSeenAt   time.Time  `json:"last_seen_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
}

const (
	DevicePending   = "pending"
	DeviceApproved  = "approved"
	DeviceDenied    = "denied"
	DeviceCancelled = "cancelled"
	DeviceExpired   = "expired"
	DeviceConsumed  = "consumed"
)

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func CreateDeviceAuthorizationTx(ctx context.Context, tx *sql.Tx, a DeviceAuthorization, now time.Time) error {
	control, err := readControl(ctx, tx)
	if err != nil {
		return err
	}
	if control.Maintenance {
		return ErrMaintenance
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_authorizations WHERE expires_at <= ?`, now.Add(-10*time.Minute).UnixMilli()); err != nil {
		return err
	}
	var retained int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM device_authorizations`).Scan(&retained); err != nil {
		return err
	}
	if retained >= 4096 {
		return fmt.Errorf("%w: too many device authorization requests", ErrConflict)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO device_authorizations
		(id, user_code_digest, exchange_challenge, label, platform, client_version,
		 control_epoch, created_at, expires_at, existing_credential_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		a.ID, a.UserCodeDigest, a.ExchangeChallenge, a.Label, a.Platform, a.ClientVersion,
		control.ControlEpoch, now.UnixMilli(), a.ExpiresAt.UnixMilli(), a.ExistingCredentialID)
	return err
}

func ReadDeviceAuthorization(ctx context.Context, q rowQueryer, id string, now time.Time) (DeviceAuthorization, error) {
	var a DeviceAuthorization
	var expires int64
	err := q.QueryRowContext(ctx, `SELECT a.id, a.user_code_digest, a.exchange_challenge, a.label, a.platform, a.client_version,
		CASE WHEN a.state IN ('pending', 'approved') AND (a.expires_at <= ? OR a.control_epoch != m.control_epoch)
		THEN 'expired' ELSE a.state END, a.expires_at, COALESCE(a.approver_id, ''),
		COALESCE(a.existing_credential_id, ''), COALESCE(a.device_id, '')
		FROM device_authorizations a CROSS JOIN meta m WHERE a.id = ? AND m.id = 1`, now.UnixMilli(), id).Scan(
		&a.ID, &a.UserCodeDigest, &a.ExchangeChallenge, &a.Label, &a.Platform, &a.ClientVersion,
		&a.State, &expires, &a.ApproverID, &a.ExistingCredentialID, &a.DeviceID)
	a.ExpiresAt = time.UnixMilli(expires).UTC()
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return a, err
}

func updateDeviceState(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func DecideDeviceAuthorizationTx(ctx context.Context, tx *sql.Tx, id, decision, principal, session string) error {
	result, err := tx.ExecContext(ctx, `UPDATE device_authorizations SET state = ?, approver_id = ?, approval_session_id = ?
		WHERE id = ? AND state = 'pending'`, decision, principal, session, id)
	if err := updateDeviceState(result, err); err != nil {
		return err
	}
	return AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "device_authorization_" + decision, "authorization_id": id}, true)
}

func CancelDeviceAuthorizationTx(ctx context.Context, tx *sql.Tx, id string) error {
	result, err := tx.ExecContext(ctx, `UPDATE device_authorizations SET state = 'cancelled'
		WHERE id = ? AND state IN ('pending', 'approved')`, id)
	return updateDeviceState(result, err)
}

func AttachDeviceCredentialTx(ctx context.Context, tx *sql.Tx, a DeviceAuthorization, deviceID, credentialID string, now time.Time) error {
	var result sql.Result
	var err error
	if a.ExistingCredentialID == "" {
		result, err = tx.ExecContext(ctx, `INSERT INTO devices (id, principal_id, credential_id, label, platform, client_version, created_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, deviceID, a.ApproverID, credentialID, a.Label, a.Platform, a.ClientVersion,
			now.UnixMilli(), now.UnixMilli())
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE devices SET credential_id = ?, revision = revision + 1,
			label = ?, platform = ?, client_version = ?, last_seen_at = ?
			WHERE id = ? AND credential_id = ?`, credentialID, a.Label, a.Platform, a.ClientVersion, now.UnixMilli(), deviceID, a.ExistingCredentialID)
	}
	if err := updateDeviceState(result, err); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `UPDATE device_authorizations SET state = 'consumed', device_id = ?
		WHERE id = ? AND state = 'approved'`, deviceID, a.ID)
	if err := updateDeviceState(result, err); err != nil {
		return err
	}
	return AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "device_authorization_consumed", "authorization_id": a.ID, "device_id": deviceID}, true)
}

const selectDevice = `SELECT d.id, d.credential_id, d.revision, d.label, d.platform, d.client_version,
	d.created_at, d.last_seen_at, c.expires_at, c.revoked_at
	FROM devices d JOIN credentials c ON c.id = d.credential_id WHERE d.principal_id = ?`

func scanDevice(row scanner, now time.Time) (Device, error) {
	var d Device
	var created, seen, expires int64
	var revoked sql.NullInt64
	err := row.Scan(&d.ID, &d.CredentialID, &d.Revision, &d.Label, &d.Platform, &d.ClientVersion, &created, &seen, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return Device{}, err
	}
	d.CreatedAt = time.UnixMilli(created).UTC()
	d.LastSeenAt = time.UnixMilli(seen).UTC()
	d.ExpiresAt = time.UnixMilli(expires).UTC()
	d.Capabilities = []string{}
	switch {
	case revoked.Valid:
		at := time.UnixMilli(revoked.Int64).UTC()
		d.RevokedAt, d.State, d.Revision = &at, "revoked", d.Revision+1
	case !d.ExpiresAt.After(now):
		d.State = DeviceExpired
	default:
		d.State, d.Enabled = "active", true
	}
	return d, nil
}

func ReadDevice(ctx context.Context, q rowQueryer, principal, id string, now time.Time) (Device, error) {
	return scanDevice(q.QueryRowContext(ctx, selectDevice+` AND d.id = ?`, principal, id), now)
}

func ReadDeviceByCredential(ctx context.Context, q rowQueryer, principal, credential string, now time.Time) (Device, error) {
	return scanDevice(q.QueryRowContext(ctx, selectDevice+` AND d.credential_id = ?`, principal, credential), now)
}

func (s *Store) ListDevices(ctx context.Context, principal string) ([]Device, error) {
	rows, err := s.reader.QueryContext(ctx, selectDevice+` ORDER BY d.id`, principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []Device
	now := time.Now()
	for rows.Next() {
		device, err := scanDevice(rows, now)
		if err != nil {
			return nil, err
		}
		devices = append(devices, device)
	}
	return devices, rows.Err()
}

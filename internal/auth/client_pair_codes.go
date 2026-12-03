package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

type ClientPairToken struct {
	Secret    string
	ExpiresAt time.Time
}

// Pair authorizations use a digest as their lookup key. They have no browser
// confirmation code or exchange challenge, so only the pair endpoint can redeem them.
func pairAuthorizationID(secret string) string { return "pair_" + credentialDigest(secret) }

func (s *Service) IssueClientPairToken(ctx context.Context, p Principal) (ClientPairToken, error) {
	if err := p.Authorize(ActionTokens, ""); err != nil {
		return ClientPairToken{}, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ClientPairToken{}, err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (ClientPairToken, error) {
		var ownerID, username string
		err := tx.QueryRowContext(ctx, selectOwner+" AND p.disabled = 0").Scan(&ownerID, &username)
		if errors.Is(err, sql.ErrNoRows) || err == nil && ownerID != p.ID {
			return ClientPairToken{}, ErrForbidden
		}
		if err != nil {
			return ClientPairToken{}, err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		a := registry.DeviceAuthorization{ID: pairAuthorizationID(secret), ExpiresAt: now.Add(5 * time.Minute)}
		if err := registry.CreateDeviceAuthorizationTx(ctx, tx, a, now); err != nil {
			return ClientPairToken{}, err
		}
		if err := registry.DecideDeviceAuthorizationTx(ctx, tx, a.ID, registry.DeviceApproved, p.ID, p.CredentialID); err != nil {
			return ClientPairToken{}, err
		}
		return ClientPairToken{Secret: secret, ExpiresAt: a.ExpiresAt}, nil
	})
}

func (s *Service) RedeemClientPairToken(ctx context.Context, secret string, metadata registry.DeviceMetadata) (DeviceExchange, error) {
	if len(secret) != base64.RawURLEncoding.EncodedLen(32) {
		return DeviceExchange{}, ErrUnauthenticated
	}
	if err := validateDeviceMetadata(metadata); err != nil {
		return DeviceExchange{}, err
	}
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (DeviceExchange, error) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		a, err := registry.ReadDeviceAuthorization(ctx, tx, pairAuthorizationID(secret), now)
		if errors.Is(err, registry.ErrNotFound) || err == nil && a.State != registry.DeviceApproved {
			return DeviceExchange{}, ErrUnauthenticated
		}
		if err != nil {
			return DeviceExchange{}, err
		}
		a.DeviceMetadata = metadata
		return s.issueDeviceCredentialTx(ctx, tx, a, now)
	})
}

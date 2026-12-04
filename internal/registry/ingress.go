package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	rt "sandbox-platform/internal/runtime"
)

// DefaultHTTPSPolicy is the part of ingress settings that accompanies a copy.
type DefaultHTTPSPolicy struct {
	Public        bool   `json:"public"`
	BotProtection string `json:"bot_protection"`
}

func (p DefaultHTTPSPolicy) Valid() bool {
	return oneOf(p.BotProtection, "off", "sleep_only", "on")
}

func readDefaultHTTPSPolicy(ctx context.Context, q queryer, machine string) (DefaultHTTPSPolicy, error) {
	policy := DefaultHTTPSPolicy{BotProtection: "off"}
	err := q.QueryRowContext(ctx, `SELECT https_public,bot_protection FROM machine_ingress WHERE machine_id=?`, machine).
		Scan(&policy.Public, &policy.BotProtection)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil
	}
	return policy, err
}

func (s *Store) DefaultHTTPSPolicy(ctx context.Context, machine string) (DefaultHTTPSPolicy, error) {
	return readDefaultHTTPSPolicy(ctx, s.reader, machine)
}

func seedDefaultHTTPS(ctx context.Context, tx *sql.Tx, machine, source, kind string, captured json.RawMessage) error {
	policy := DefaultHTTPSPolicy{BotProtection: "off"}
	switch {
	case kind == "create":
		policy.Public = true
	case kind == "restore" || kind == rt.VMRestore:
		if len(captured) != 0 {
			var meta struct {
				DefaultHTTPS *DefaultHTTPSPolicy `json:"default_https_policy"`
			}
			if err := json.Unmarshal(captured, &meta); err != nil {
				return err
			}
			if meta.DefaultHTTPS != nil {
				policy = *meta.DefaultHTTPS
			}
		}
	case source != "":
		var err error
		policy, err = readDefaultHTTPSPolicy(ctx, tx, source)
		if err != nil {
			return err
		}
	}
	if !policy.Valid() {
		return ErrInvalid
	}
	if !policy.Public && policy.BotProtection == "off" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO machine_ingress
		(machine_id,revision,https_mode,https_port,https_protocol,ssh_enabled,ssh_revision,bot_protection,https_public)
		VALUES (?,1,'auto',0,'',1,1,?,?)`, machine, policy.BotProtection, policy.Public)
	return err
}

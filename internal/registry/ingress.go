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
	Mode          string `json:"mode,omitempty"`
	Port          uint16 `json:"port,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
}

func ValidDefaultHTTPSUpstream(mode string, port uint16, protocol string) bool {
	switch mode {
	case "", "auto":
		return port == 0 && protocol == ""
	case "manual":
		return port > 0 && oneOf(protocol, "", "http", "https")
	default:
		return false
	}
}

func (p DefaultHTTPSPolicy) Valid() bool {
	return oneOf(p.BotProtection, "off", "sleep_only", "on") && ValidDefaultHTTPSUpstream(p.Mode, p.Port, p.Protocol)
}

func readDefaultHTTPSPolicy(ctx context.Context, q queryer, machine string) (DefaultHTTPSPolicy, error) {
	policy := DefaultHTTPSPolicy{Mode: "auto", BotProtection: "off"}
	err := q.QueryRowContext(ctx, `SELECT https_public,bot_protection,https_mode,https_port,https_protocol FROM machine_ingress WHERE machine_id=?`, machine).
		Scan(&policy.Public, &policy.BotProtection, &policy.Mode, &policy.Port, &policy.Protocol)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil
	}
	return policy, err
}

func (s *Store) DefaultHTTPSPolicy(ctx context.Context, machine string) (DefaultHTTPSPolicy, error) {
	return readDefaultHTTPSPolicy(ctx, s.reader, machine)
}

func seedDefaultHTTPS(ctx context.Context, tx *sql.Tx, machine, source, kind string, captured json.RawMessage, organization ...string) error {
	policy := DefaultHTTPSPolicy{Mode: "auto", BotProtection: "off"}
	switch {
	case kind == "create":
		policy.Public = true
		if len(organization) != 0 {
			org, err := readOrganizationDefaults(ctx, tx, organization[0])
			if err != nil {
				return err
			}
			if org.BotProtection != nil {
				policy.BotProtection = *org.BotProtection
			}
		}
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
	if policy.Mode == "" {
		policy.Mode = "auto"
	}
	if !policy.Public && policy.BotProtection == "off" && policy.Mode == "auto" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO machine_ingress
		(machine_id,revision,https_mode,https_port,https_protocol,ssh_enabled,ssh_revision,bot_protection,https_public)
		VALUES (?,1,?,?,?,1,1,?,?)`, machine, policy.Mode, policy.Port, policy.Protocol, policy.BotProtection, policy.Public)
	return err
}

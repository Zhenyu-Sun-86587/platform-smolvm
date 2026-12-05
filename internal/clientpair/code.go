// Package clientpair defines the portable pairing envelope shared by the API and CLI.
package clientpair

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"sandbox-platform/internal/brand"
)

const Path = "/v1/auth/client-pair-codes"
const prefix = "dfp1_"

type Code struct {
	Origin     string `json:"u"`
	CertSHA256 string `json:"c,omitempty"`
	Token      string `json:"p,omitempty"`
}

func (c Code) Encode() (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func Decode(value string) (Code, error) {
	value = strings.TrimSpace(value)
	if code, ok := strings.CutPrefix(value, brand.Command+" pair "); ok {
		value = code
	} else {
		value = strings.TrimPrefix(value, "sandboxctl pair ")
	}
	encoded, ok := strings.CutPrefix(strings.TrimSpace(value), prefix)
	if !ok || len(encoded) > 8192 {
		return Code{}, errors.New("expected a dfp1_ pair code from the Web Console")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	var c Code
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Origin == "" {
		return Code{}, errors.New("invalid pair code")
	}
	return c, nil
}

type Credential struct {
	DeviceID     string    `json:"device_id"`
	CredentialID string    `json:"credential_id"`
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expires_at"`
	Username     string    `json:"username"`
}

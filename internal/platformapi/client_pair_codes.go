package platformapi

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/clientpair"
	"sandbox-platform/internal/registry"
)

func (s *Server) createClientPairCode(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	code := clientpair.Code{Origin: s.Config.API.PublicOrigin}
	if path := s.Config.API.TLSCert; path != "" && !s.Config.API.PairCodeUseSystemTrust {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		block, rest := pem.Decode(raw)
		for block != nil && block.Type != "CERTIFICATE" {
			block, rest = pem.Decode(rest)
		}
		if block == nil {
			return errors.New("invalid platform TLS certificate")
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(leaf.Raw)
		code.CertSHA256 = hex.EncodeToString(digest[:])
	}
	token, err := s.Auth.IssueClientPairToken(r.Context(), p)
	if err != nil {
		return err
	}
	code.Token = token.Secret
	encoded, err := code.Encode()
	if err != nil {
		return err
	}
	return write(w, http.StatusCreated, map[string]any{
		"pair_code": encoded, "command": brand.Command + " pair " + encoded, "origin": code.Origin,
		"cert_sha256": code.CertSHA256, "expires_at": token.ExpiresAt,
	})
}

// Bound anonymous redemption traffic to 60 attempts per minute per installation.
func (s *Server) clientPairRedeemer() func(http.ResponseWriter, *http.Request) error {
	var mu sync.Mutex
	var attempts [60]time.Time
	var next int
	return func(w http.ResponseWriter, r *http.Request) error {
		mu.Lock()
		now := time.Now()
		if now.Sub(attempts[next]) < time.Minute {
			mu.Unlock()
			w.Header().Set("Retry-After", "60")
			return errPairRateLimit
		}
		attempts[next] = now
		next = (next + 1) % len(attempts)
		mu.Unlock()
		var input struct {
			registry.DeviceMetadata
			Token string `json:"pair_token"`
		}
		if err := enrollmentJSON(w, r, &input, 1024); err != nil {
			return err
		}
		result, err := s.Auth.RedeemClientPairToken(r.Context(), input.Token, input.DeviceMetadata)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, clientpair.Credential{
			DeviceID: result.Device.ID, CredentialID: result.Device.CredentialID, Token: result.Credential,
			ExpiresAt: result.Device.ExpiresAt, Username: result.Username,
		})
	}
}

var errPairRateLimit = errors.New("too many pair code redemption attempts")

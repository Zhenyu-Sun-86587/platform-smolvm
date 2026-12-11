package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

var errManagedSSHOrigin = errors.New("SSH Include belongs to a different Platform origin; run pock ssh-config sync --install")

func managedSSHOriginPin(origin string) string {
	digest := sha256.Sum256([]byte(origin))
	return hex.EncodeToString(digest[:])
}

func (state installedSSH) matchesOrigin(origin string) bool {
	return state.OriginPin == "" || state.OriginPin == managedSSHOriginPin(origin)
}

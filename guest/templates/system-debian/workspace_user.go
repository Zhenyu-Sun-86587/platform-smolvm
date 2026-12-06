// Package systemdebian provides guest setup shared by image builders and live System machines.
package systemdebian

import _ "embed"

const (
	WorkspaceUser = "pock"
	WorkspaceHome = "/home/" + WorkspaceUser
)

// RetireLegacyLogin runs in a subshell so that a login command can follow it
// without inheriting its umask, traps or lock descriptor.
//
//go:embed retire-legacy-login.sh
var RetireLegacyLogin string

// Package systemdebian provides guest setup shared by image builders and live System machines.
package systemdebian

import _ "embed"

const (
	WorkspaceUser = "pock"
	WorkspaceHome = "/home/" + WorkspaceUser
)

// EnsureDevUser runs in a subshell so that a login command can follow it
// without inheriting its umask, traps or lock descriptor.
//
//go:embed ensure-dev-user.sh
var EnsureDevUser string

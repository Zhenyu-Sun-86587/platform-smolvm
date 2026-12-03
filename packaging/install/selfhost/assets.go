// Package selfhost carries the same provisioning helpers used by release tooling.
package selfhost

import "embed"

//go:embed selfhost_helper.py selfhost-egress.sh kernel-cow-wizard.sh
var Files embed.FS

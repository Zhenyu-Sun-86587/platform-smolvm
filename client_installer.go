package platform

import _ "embed"

// ClientInstaller is the release installer bundled with pock.
//
//go:embed install-client.sh
var ClientInstaller string

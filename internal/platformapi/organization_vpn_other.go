//go:build !linux

package platformapi

import (
	"syscall"

	rt "sandbox-platform/internal/runtime"
)

func bindVPNDevice(syscall.RawConn, string) error { return rt.ErrUnsupported }

func vpnTunnelDevice(string) bool { return false }

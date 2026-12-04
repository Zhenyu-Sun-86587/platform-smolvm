//go:build !linux

package platformapi

import (
	"context"
	"net"
	"syscall"

	rt "sandbox-platform/internal/runtime"
)

func bindVPNDevice(syscall.RawConn, string) error { return rt.ErrUnsupported }

func vpnTunnelDevice(string) bool { return false }

func ingressTCPListener(ctx context.Context, address, device string) (net.Listener, error) {
	if device != "" {
		return nil, rt.ErrUnsupported
	}
	return (&net.ListenConfig{}).Listen(ctx, "tcp", address)
}

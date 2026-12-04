package platformapi

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func bindVPNDevice(raw syscall.RawConn, device string) error {
	var result error
	if err := raw.Control(func(fd uintptr) {
		result = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, device)
	}); err != nil {
		return err
	}
	return result
}

func vpnTunnelDevice(name string) bool {
	// Both Linux WireGuard and the Tailscale TUN device are layer 3.
	// In particular an Ethernet device carrying CGNAT addresses is not a VPN.
	hardwareType, err := os.ReadFile(filepath.Join("/sys/class/net", name, "type"))
	return err == nil && strings.TrimSpace(string(hardwareType)) == "65534"
}

func ingressTCPListener(ctx context.Context, address, device string) (net.Listener, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var result error
		if err := raw.Control(func(fd uintptr) {
			result = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}); err != nil {
			return err
		}
		if result == nil && device != "" {
			result = bindVPNDevice(raw, device)
		}
		return result
	}}
	return config.Listen(ctx, "tcp", address)
}

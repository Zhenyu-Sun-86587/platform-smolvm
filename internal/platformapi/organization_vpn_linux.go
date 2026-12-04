package platformapi

import (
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

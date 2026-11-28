package guesttransport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type vsockAddr struct {
	cid, port uint32
}

func (addr vsockAddr) Network() string { return "vsock" }
func (addr vsockAddr) String() string  { return fmt.Sprintf("%d:%d", addr.cid, addr.port) }

type vsockConn struct {
	*os.File
	remote vsockAddr
}

func (conn *vsockConn) LocalAddr() net.Addr {
	return vsockAddr{cid: unix.VMADDR_CID_ANY, port: unix.VMADDR_PORT_ANY}
}
func (conn *vsockConn) RemoteAddr() net.Addr { return conn.remote }

// DialHost connects to the host CID over Linux virtio-vsock without DNS, HTTP
// proxies, or fallback to the platform's public management server.
func DialHost(ctx context.Context, port uint32) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening Guest relay socket: %w", err)
	}
	err = unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port})
	if errors.Is(err, unix.EINPROGRESS) || errors.Is(err, unix.EALREADY) {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		for ctx.Err() == nil {
			var n int
			n, err = unix.Poll(poll, 50)
			if errors.Is(err, unix.EINTR) || err == nil && n == 0 {
				continue
			}
			if err == nil {
				var result int
				result, err = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
				if err == nil && result != 0 {
					err = unix.Errno(result)
				}
			}
			break
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("connecting to Guest relay port %d: %w", port, err)
	}
	file := os.NewFile(uintptr(fd), "Guest relay")
	return &vsockConn{File: file, remote: vsockAddr{cid: unix.VMADDR_CID_HOST, port: port}}, nil
}

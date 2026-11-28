//go:build !linux

package guesttransport

import (
	"context"
	"errors"
	"net"
)

func DialHost(context.Context, uint32) (net.Conn, error) {
	return nil, errors.New("the Guest relay requires Linux virtio-vsock")
}

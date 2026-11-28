package gateway

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestRawUDPPreservesPacketsAndRevokesFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bind := func() *net.UDPConn {
		t.Helper()
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.Close() })
		return socket
	}
	upstream := bind()
	ingress := bind()
	go func() {
		b := make([]byte, MaxDatagram)
		for {
			n, addr, err := upstream.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			if _, err := upstream.WriteToUDPAddrPort(b[:n], addr); err != nil {
				return
			}
		}
	}()
	var allowed atomic.Bool
	allowed.Store(true)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		RawUDP(ctx, ingress, make(chan struct{}, 4), func(ctx context.Context) (net.Conn, func(context.Context) error, func(), error) {
			c, err := net.DialUDP("udp4", nil, upstream.LocalAddr().(*net.UDPAddr))
			check := func(context.Context) error {
				if !allowed.Load() {
					return net.ErrClosed
				}
				return nil
			}
			return c, check, func() {}, err
		})
	}()
	client, err := net.DialUDP("udp4", nil, ingress.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	messages := [][]byte{[]byte("first"), {}, bytes.Repeat([]byte{42}, 48<<10), []byte("last")}
	for _, msg := range messages {
		if _, err := client.Write(msg); err != nil {
			t.Fatal(err)
		}
	}
	payload := make([]byte, MaxDatagram)
	for _, msg := range messages {
		n, err := client.Read(payload)
		if err != nil || !bytes.Equal(payload[:n], msg) {
			t.Fatalf("received %d bytes, wanted %d, error %v", n, len(msg), err)
		}
	}
	allowed.Store(false)
	_ = client.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := client.Write([]byte("revoked")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(payload); !errors.Is(err, context.DeadlineExceeded) {
		var nerr net.Error
		if !errors.As(err, &nerr) || !nerr.Timeout() {
			t.Fatalf("revoked client read returned %v", err)
		}
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("gateway did not stop")
	}
}

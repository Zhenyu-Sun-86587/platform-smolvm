package gateway

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

const MaxDatagram = 65507

// RawTCP copies each direction until EOF, revocation, or a failed write.
func RawTCP(ctx context.Context, client, backend net.Conn, check func(context.Context) error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closeBoth := func() { _ = client.Close(); _ = backend.Close() }
	defer closeBoth()
	go RecheckWhileActive(ctx, check, func(error) { closeBoth() })
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	var group sync.WaitGroup
	group.Add(2)
	for _, pair := range [][2]net.Conn{{client, backend}, {backend, client}} {
		go func() {
			defer group.Done()
			dst, src := pair[0], pair[1]
			writer := messageWriter(func(data []byte) error {
				if err := check(ctx); err != nil {
					return err
				}
				n, err := dst.Write(data)
				if err == nil && n != len(data) {
					return io.ErrShortWrite
				}
				return err
			})
			if _, err := io.CopyBuffer(writer, src, make([]byte, 32<<10)); err != nil {
				closeBoth()
			} else if err := closeWrite(dst); err != nil {
				closeBoth()
			}
		}()
	}
	group.Wait()
}

type RawDatagramDial func(context.Context) (net.Conn, func(context.Context) error, func(), error)

// RawUDP keeps one bounded flow per client address. Each queued slice is one
// datagram and each connected backend read yields at most one response.
func RawUDP(ctx context.Context, public *net.UDPConn, slots chan struct{}, dial RawDatagramDial) {
	ctx, cancel := context.WithCancel(ctx)
	type flow struct {
		packets chan []byte
	}
	var mu sync.Mutex
	flows := make(map[netip.AddrPort]*flow)
	var group sync.WaitGroup
	defer func() { cancel(); group.Wait() }()
	stop := context.AfterFunc(ctx, func() { _ = public.Close() })
	defer stop()
	b := make([]byte, MaxDatagram+1)
	for {
		n, addr, err := public.ReadFromUDPAddrPort(b)
		if err != nil {
			return
		}
		if n > MaxDatagram {
			continue
		}
		key := addr
		mu.Lock()
		f := flows[key]
		if f == nil {
			select {
			case slots <- struct{}{}:
			default:
				mu.Unlock()
				continue
			}
			f = &flow{packets: make(chan []byte, 4)}
			flows[key] = f
			group.Add(1)
			go func() {
				defer group.Done()
				defer func() {
					mu.Lock()
					delete(flows, key)
					mu.Unlock()
					<-slots
				}()
				rawUDPFlow(ctx, public, addr, f.packets, dial)
			}()
		}
		if len(f.packets) < cap(f.packets) {
			packet := make([]byte, n)
			copy(packet, b[:n])
			f.packets <- packet
		}
		mu.Unlock()
	}
}

func rawUDPFlow(ctx context.Context, public *net.UDPConn, addr netip.AddrPort, packets <-chan []byte, dial RawDatagramDial) {
	backend, check, release, err := dial(ctx)
	if err != nil {
		return
	}
	defer release()
	defer backend.Close()
	stop := context.AfterFunc(ctx, func() { _ = backend.Close() })
	defer stop()
	const idle = 30 * time.Second
	_ = backend.SetReadDeadline(time.Now().Add(idle))
	_ = backend.SetWriteDeadline(time.Now().Add(idle))
	finished := make(chan struct{})
	defer func() { _ = backend.Close(); <-finished }()
	go func() {
		defer close(finished)
		b := make([]byte, MaxDatagram)
		for {
			n, err := backend.Read(b)
			if err != nil || check(ctx) != nil {
				_ = backend.Close()
				return
			}
			if _, err = public.WriteToUDPAddrPort(b[:n], addr); err != nil {
				_ = backend.Close()
				return
			}
			_ = backend.SetReadDeadline(time.Now().Add(idle))
		}
	}()
	watch := authWatchFrom(ctx)
	var (
		changed      <-chan struct{}
		releaseWatch func()
	)
	subscribeAndCheck := func() bool {
		if releaseWatch != nil {
			releaseWatch()
			releaseWatch = nil
			changed = nil
		}
		if watch != nil {
			changed, releaseWatch = watch()
		}
		return check(ctx) == nil
	}
	defer func() {
		if releaseWatch != nil {
			releaseWatch()
		}
	}()
	if !subscribeAndCheck() {
		return
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(time.Second)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-finished:
			return
		case <-changed:
			if !subscribeAndCheck() {
				return
			}
			resetTimer()
		case <-timer.C:
			if !subscribeAndCheck() {
				return
			}
			resetTimer()
		case b := <-packets:
			if check(ctx) != nil {
				return
			}
			_ = backend.SetWriteDeadline(time.Now().Add(idle))
			if _, err := backend.Write(b); err != nil {
				return
			}
			_ = backend.SetReadDeadline(time.Now().Add(idle))
		}
	}
}

// Package localbrowser forwards CDP messages without interpreting them.
package localbrowser

import (
	"context"

	"github.com/coder/websocket"
)

const Capability = "browser_cdp"

// Relay ends both directions when either side closes. CDP messages may
// contain screenshots, so allow larger frames while keeping a bounded limit.
func Relay(ctx context.Context, first, second *websocket.Conn) {
	for _, conn := range []*websocket.Conn{first, second} {
		conn.SetReadLimit(16 << 20)
		defer conn.CloseNow()
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{}, 2)
	copyMessages := func(src, dst *websocket.Conn) {
		defer func() { done <- struct{}{} }()
		for {
			kind, data, err := src.Read(call)
			if err != nil || dst.Write(call, kind, data) != nil {
				return
			}
		}
	}
	go copyMessages(first, second)
	go copyMessages(second, first)
	<-done
	cancel()
	<-done
}

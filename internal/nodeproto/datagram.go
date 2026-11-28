package nodeproto

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/coder/websocket"
)

// MaxDatagramSize is the largest IPv4 UDP payload.
const MaxDatagramSize = 65507

// DatagramConn carries exactly one UDP payload per binary message, including
// empty payloads. It uses the stream connection's deadline and authority hooks.
type DatagramConn struct{ *FramedConn }

func NewDatagramConn(ctx context.Context, ws *websocket.Conn, local, remote string) *DatagramConn {
	conn := NewFramedConn(ctx, ws, local, remote)
	ws.SetReadLimit(MaxDatagramSize)
	return &DatagramConn{conn}
}

func (c *DatagramConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	ctx, done := c.read.begin(c.ctx)
	defer done()
	kind, packet, err := c.ws.Read(ctx)
	if err != nil {
		c.cancel()
		if cause := context.Cause(ctx); cause != nil {
			return 0, cause
		}
		return 0, err
	}
	if kind != websocket.MessageBinary || len(packet) > MaxDatagramSize {
		_ = c.Close()
		return 0, errors.New("invalid Node UDP frame")
	}
	n := copy(p, packet)
	if len(packet) > len(p) {
		return n, io.ErrShortBuffer
	}
	return n, nil
}

func (c *DatagramConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	if len(p) > MaxDatagramSize {
		return 0, io.ErrShortBuffer
	}
	if err := c.writeFrame(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *DatagramConn) CloseWrite() error { return c.Close() }

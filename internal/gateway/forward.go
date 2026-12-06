// Package gateway forwards authorized connections to validated loopback publications.
package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const ForwardingHeader = "X-Sandbox-Forwarding"
const WakeHeader = "X-Sandbox-Wake-Ms"
const UpstreamReasonHeader = "X-Sandbox-Upstream-Reason"

type Backend struct {
	Port        uint16
	WakeWait    time.Duration
	Protocol    string
	ServerName  string
	DialPrivate func(context.Context) (net.Conn, error)
	// Observe receives the result of authorized upstream traffic.
	Observe func(error) string
}

// Dial is called with a backend resolved from the current binding and port table.
// Recheck revalidates binding identity and service revision at the dial boundary.
func (b Backend) Dial(ctx context.Context, recheck func(context.Context) error) (net.Conn, error) {
	if b.Port == 0 {
		return nil, errors.New("service has no loopback port")
	}
	if err := recheck(ctx); err != nil {
		return nil, err
	}
	var conn net.Conn
	var err error
	if b.DialPrivate != nil {
		conn, err = b.DialPrivate(ctx)
	} else {
		d := net.Dialer{Timeout: 8 * time.Second}
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(b.Port))))
	}
	// HTTP needs an actual response, including the upstream TLS handshake.
	if b.Observe != nil && b.Protocol != "http" && b.Protocol != "https" {
		b.Observe(err)
	}
	return conn, err
}
func clean(h http.Header) {
	for k := range h {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "x-sandbox-") || strings.HasPrefix(lower, "x-forwarded-") || lower == "forwarded" || lower == "proxy-authorization" || lower == "x-real-ip" {
			h.Del(k)
		}
	}
}

const LoopbackSessionCookie = "sandbox-loopback-session"

func reservedCookie(name string) bool {
	return strings.EqualFold(name, LoopbackSessionCookie) || strings.HasPrefix(strings.ToLower(name), "__host-sandbox-")
}
func StripRequest(r *http.Request) {
	clean(r.Header)
	r.Header.Del("Authorization")
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	for _, c := range cookies {
		if !reservedCookie(c.Name) {
			r.AddCookie(c)
		}
	}
}

type trackedConn struct {
	net.Conn
	started *atomic.Bool
}

func (c trackedConn) Write(b []byte) (int, error) { c.started.Store(true); return c.Conn.Write(b) }
func (c trackedConn) CloseWrite() error {
	return closeWrite(c.Conn)
}

func closeWrite(conn net.Conn) error {
	half, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("service stream does not support closing its write side")
	}
	return half.CloseWrite()
}

// AuthWatch registers a one-shot change watcher that closes its channel when
// authorization state (credentials, principals, or memberships) mutates.
type AuthWatch func() (<-chan struct{}, func())

type authWatchKey struct{}

// WithAuthWatch attaches an authorization change watcher to ctx so active
// gateway streams react immediately to revocation events instead of waiting for
// the periodic fallback check.
func WithAuthWatch(ctx context.Context, watch AuthWatch) context.Context {
	if watch == nil {
		return ctx
	}
	return context.WithValue(ctx, authWatchKey{}, watch)
}

func authWatchFrom(ctx context.Context) AuthWatch {
	watch, _ := ctx.Value(authWatchKey{}).(AuthWatch)
	return watch
}

// RecheckWhileActive closes a live access path when its authorization expires
// or is revoked. When ctx carries an AuthWatch via WithAuthWatch, each watch
// generation is registered before check runs so mutations committed before start
// or concurrently with check are never missed, while a 1-second timer bounds
// time-based TTL expiry.
func RecheckWhileActive(ctx context.Context, check func(context.Context) error, denied func(error)) {
	watch := authWatchFrom(ctx)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		var (
			changed <-chan struct{}
			release func()
		)
		if watch != nil {
			changed, release = watch()
		}
		if err := check(ctx); err != nil {
			if release != nil {
				release()
			}
			denied(err)
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(time.Second)
		select {
		case <-ctx.Done():
			if release != nil {
				release()
			}
			return
		case <-changed:
		case <-timer.C:
		}
		if release != nil {
			release()
		}
	}
}

// HTTP uses a fresh transport for each request. Even if Transport asks for a
// second connection the single-dial guard rejects it before writing any bytes.
func (b Backend) HTTP(w http.ResponseWriter, r *http.Request, check func(context.Context) error) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go RecheckWhileActive(ctx, check, func(error) { cancel() })
	r = r.WithContext(ctx)
	var dialed, admitted, started atomic.Bool
	transport := &http.Transport{Proxy: nil, ForceAttemptHTTP2: false, DisableKeepAlives: true, ResponseHeaderTimeout: 2 * time.Minute, TLSHandshakeTimeout: 8 * time.Second, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: b.ServerName}}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if !dialed.CompareAndSwap(false, true) {
			return nil, errors.New("backend request may not be replayed")
		}
		conn, err := b.Dial(ctx, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			admitted.Store(true)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return trackedConn{conn, &started}, nil
	}
	defer transport.CloseIdleConnections()
	proxy := httputil.ReverseProxy{Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = "http"
			if b.Protocol == "https" {
				p.Out.URL.Scheme = "https"
			}
			p.Out.URL.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(int(b.Port)))
			p.Out.Host = p.In.Host
			p.Out.GetBody = nil
			StripRequest(p.Out)
			p.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			if b.Observe != nil {
				b.Observe(nil)
			}
			clean(resp.Header)
			if b.WakeWait > 0 {
				resp.Header.Set(WakeHeader, strconv.FormatInt(b.WakeWait.Milliseconds(), 10))
			}
			clean(resp.Trailer)
			cookies := resp.Header.Values("Set-Cookie")
			resp.Header.Del("Set-Cookie")
			for _, v := range cookies {
				name, _, ok := strings.Cut(v, "=")
				if ok && !reservedCookie(strings.TrimSpace(name)) && !strings.Contains(strings.ToLower(v), "; domain=") && !strings.Contains(strings.ToLower(v), ";domain=") {
					resp.Header.Add("Set-Cookie", v)
				}
			}
			// Guest trailers could contain platform headers announced after the initial response.
			resp.Trailer = nil
			resp.Header.Del("Trailer")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			stage := "not_started"
			if started.Load() {
				stage = "may_have_started"
			}
			w.Header().Set(ForwardingHeader, stage)
			if b.Observe != nil && admitted.Load() {
				if reason := b.Observe(err); reason != "" {
					w.Header().Set(UpstreamReasonHeader, reason)
				}
			}
			http.Error(w, "Service backend unavailable", 502)
		}}
	proxy.ServeHTTP(w, r)
}
func (b Backend) Tunnel(ctx context.Context, ws *websocket.Conn, check func(context.Context) error, controlFrames bool) error {
	conn, err := b.Dial(ctx, check)
	if err != nil {
		return err
	}
	defer conn.Close()
	return TunnelStream(ctx, ws, check, controlFrames, ReaderSource(conn), conn, func() error { return closeWrite(conn) })
}

type messageWriter func([]byte) error

func (w messageWriter) Write(data []byte) (int, error) {
	if err := w(data); err != nil {
		return 0, err
	}
	return len(data), nil
}

// ReaderSource sends a byte stream in bounded WebSocket messages.
func ReaderSource(r io.Reader) func(func([]byte) error) error {
	return func(send func([]byte) error) error {
		_, err := io.Copy(messageWriter(send), struct{ io.Reader }{r})
		return err
	}
}

type tunnelControl struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Error   struct {
		Message string `json:"message"`
	} `json:"error"`
}

func readControl(kind websocket.MessageType, msg []byte, want string) error {
	var frame tunnelControl
	if kind == websocket.MessageText && json.Unmarshal(msg, &frame) == nil {
		switch {
		case frame.Type == want:
			return nil
		case frame.Message != "":
			return errors.New(frame.Message)
		case frame.Error.Message != "":
			return errors.New(frame.Error.Message)
		}
	}
	return errors.New("invalid tunnel control frame")
}

// TunnelStream serves an authorized backend or consumes the same tunnel as a client.
// On the server check is required before and throughout forwarding.
func TunnelStream(ctx context.Context, ws *websocket.Conn, check func(context.Context) error, controls bool,
	source func(func([]byte) error) error, sink io.Writer, closeWrite func() error) error {
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ws.SetReadLimit(1 << 20)
	if controls {
		if check != nil {
			if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"ready"}`)); err != nil {
				return err
			}
		} else {
			ready, stop := context.WithTimeout(ctx, 2*time.Minute)
			kind, msg, err := ws.Read(ready)
			stop()
			if err != nil {
				return err
			}
			if err := readControl(kind, msg, "ready"); err != nil {
				return err
			}
		}
	}
	results := make(chan error, 3)
	if check != nil {
		go RecheckWhileActive(ctx, check, func(err error) { results <- err })
	}
	go func() {
		err := source(func(data []byte) error { return ws.Write(ctx, websocket.MessageBinary, data) })
		if err == nil && controls {
			err = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"close_write"}`))
		}
		results <- err
	}()
	go func() {
		half := false
		for {
			kind, msg, err := ws.Read(ctx)
			switch {
			case err != nil:
				if check == nil && websocket.CloseStatus(err) == websocket.StatusNormalClosure && !half {
					err = closeWrite()
				}
			case kind == websocket.MessageBinary && !half:
				var n int
				n, err = sink.Write(msg)
				if err == nil && n != len(msg) {
					err = io.ErrShortWrite
				}
				if err == nil {
					continue
				}
			case controls && !half:
				err = readControl(kind, msg, "close_write")
				if err == nil {
					err = closeWrite()
				}
				if err == nil && check != nil {
					results <- nil
					half = true
					continue // A peer FIN still permits disconnect, but no further input.
				}
			default:
				err = errors.New("invalid tunnel frame")
			}
			results <- err
			return
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil || !controls {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (b Backend) URL() string {
	scheme := "http"
	if b.Protocol == "https" {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(int(b.Port)))
}

package nodeclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/runtime/workerclient"
)

type Config struct {
	Endpoint    string
	Authority   nodeproto.Authority
	TLS         *tls.Config
	NodeSPKIPin string
	Authorize   func(context.Context) error
	SelectNode  func(context.Context, nodeproto.NodeIdentity) (nodeproto.NodeIdentity, error)
}

type Client struct {
	endpoint   string
	authority  nodeproto.Authority
	pin        string
	serverName string
	control    *http.Client
	stream     *http.Client
	authorize  func(context.Context) error
	selectNode func(context.Context, nodeproto.NodeIdentity) (nodeproto.NodeIdentity, error)

	mu            sync.RWMutex
	routeInfo     map[nodeproto.Route]nodeproto.RouteInfo
	lastHandshake nodeproto.NodeIdentity
	hostBootID    string
}

func New(config Config) (*Client, error) {
	u, err := url.Parse(config.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, errors.New("Node endpoint must be an HTTPS origin")
	}
	if !config.Authority.Valid() || !nodeproto.ValidDigest(config.NodeSPKIPin) || config.TLS == nil ||
		config.TLS.InsecureSkipVerify || config.TLS.RootCAs == nil ||
		(len(config.TLS.Certificates) == 0 && config.TLS.GetClientCertificate == nil) {
		return nil, errors.New("Node client requires pinned authority, peer roots and a controller certificate")
	}
	tlsConfig := config.TLS.Clone()
	tlsConfig.MinVersion = tls.VersionTLS13
	tlsConfig.NextProtos = []string{"http/1.1"}
	verify := tlsConfig.VerifyConnection
	tlsConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		if nodeproto.PeerDeadline(cs.VerifiedChains).IsZero() || len(cs.PeerCertificates) == 0 {
			return errors.New("Node certificate must be verified")
		}
		if err := nodeproto.VerifyPeer(cs.PeerCertificates[0], config.NodeSPKIPin, nodeproto.WorkerURI(config.Authority)); err != nil {
			return err
		}
		if verify != nil {
			return verify(cs)
		}
		return nil
	}
	newHTTPClient := func(limit int) *http.Client {
		dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
		return &http.Client{
			Transport: &http.Transport{
				DialContext: dialer.DialContext, TLSClientConfig: tlsConfig,
				MaxConnsPerHost: limit, MaxIdleConnsPerHost: 8, IdleConnTimeout: 60 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 135 * time.Second,
				MaxResponseHeaderBytes: 32 << 10, DisableCompression: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	u.Path = ""
	return &Client{endpoint: u.String(), authority: config.Authority, pin: config.NodeSPKIPin, serverName: tlsConfig.ServerName,
		control: newHTTPClient(nodeproto.ControlSlots + nodeproto.GuestSlots + nodeproto.StorageSlots),
		stream:  newHTTPClient(nodeproto.StreamSlots), authorize: config.Authorize, selectNode: config.SelectNode, routeInfo: make(map[nodeproto.Route]nodeproto.RouteInfo)}, nil
}

func (c *Client) authorizeRequest(ctx context.Context) error {
	if c.authorize != nil {
		return c.authorize(ctx)
	}
	return nil
}

func (c *Client) CloseIdleConnections() {
	c.control.CloseIdleConnections()
	c.stream.CloseIdleConnections()
}

func (c *Client) Handshake(ctx context.Context) (nodeproto.Handshake, error) {
	out, err := request[nodeproto.Empty, nodeproto.Handshake](ctx, c, nodeproto.Route{}, nodeproto.HandshakePath, nodeproto.Empty{})
	if err != nil {
		return out, err
	}
	if out.Protocol != nodeproto.Version || out.Authority != c.authority || !out.Identity().Valid() ||
		!nodeproto.ValidID(out.HostBootID) || out.Coverage != nodeproto.KnownOnly || len(out.Routes) == 0 {
		return nodeproto.Handshake{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	routes := make(map[nodeproto.Route]nodeproto.RouteInfo, len(out.Routes))
	for _, route := range out.Routes {
		if _, duplicate := routes[route.Route]; duplicate || !route.Valid() {
			return nodeproto.Handshake{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
		}
		routes[route.Route] = route
	}
	c.mu.Lock()
	c.routeInfo = routes
	c.lastHandshake = out.Identity()
	c.hostBootID = out.HostBootID
	c.mu.Unlock()
	return out, nil
}

func (c *Client) migrationBootID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hostBootID
}

func (c *Client) Gate(ctx context.Context) (nodeproto.Gate, error) {
	return request[nodeproto.Empty, nodeproto.Gate](ctx, c, nodeproto.Route{}, nodeproto.GatePath, nodeproto.Empty{})
}

func (c *Client) SetGate(ctx context.Context, in nodeproto.SetGate) (nodeproto.Gate, error) {
	return request[nodeproto.SetGate, nodeproto.Gate](ctx, c, nodeproto.Route{}, nodeproto.SetGatePath, in)
}

func call[In, Out any](ctx context.Context, a *Adapter, path string, in In) (Out, error) {
	return request[In, Out](ctx, a.client, a.scope, path, in)
}

func request[In, Out any](ctx context.Context, c *Client, scope nodeproto.Route, path string, in In) (out Out, err error) {
	timeout := 20 * time.Second
	switch path {
	case nodeproto.WorkerPath + "resources", nodeproto.WorkerPath + "resize":
		timeout = 35 * time.Second
	case nodeproto.GuestPingPath, nodeproto.GuestCapabilitiesPath, nodeproto.GuestExecPath, nodeproto.GuestUploadPath, nodeproto.VolumeApplyPath, nodeproto.WorkerPath + "disk-backup", nodeproto.MigrationSendPath:
		timeout = 135 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	node, check, err := c.requestIdentity(ctx, path, in)
	if err != nil {
		return out, err
	}
	if check != nil {
		go watchAuthority(ctx.Done(), time.Time{}, cancel, check)
	}
	envelope := nodeproto.Envelope[In]{Protocol: nodeproto.Version, Authority: c.authority, Node: node, Route: scope, Request: in}
	raw, err := json.Marshal(envelope)
	limit := nodeproto.ControlRequestLimit
	if path == nodeproto.MigrationSendPath {
		limit = nodeproto.MigrationHeaderLimit
	}
	if err != nil || len(raw) > limit {
		return out, &nodeproto.Failure{Code: nodeproto.CodeInvalid}
	}
	if path == nodeproto.SubmitBootEnvironmentPath {
		defer clear(raw)
	}
	var sending atomic.Bool
	req, err := http.NewRequestWithContext(tracePeer(ctx, cancel, &sending), http.MethodPost, c.endpoint+path, bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	// A POST never provides a replayable body or an HTTP idempotency header.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	mutation := requestMutates(path, in)
	res, err := c.control.Do(req)
	if err != nil {
		return out, transportError(mutation && sending.Load())
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, nodeproto.ControlReplyLimit+1))
	if err != nil || len(data) > nodeproto.ControlReplyLimit ||
		res.TLS == nil || nodeproto.PeerDeadline(res.TLS.VerifiedChains).IsZero() {
		return out, transportError(mutation)
	}
	if res.StatusCode != http.StatusOK {
		var failure nodeproto.Failure
		if json.Unmarshal(data, &failure) != nil || failure.Code == "" {
			return out, transportError(mutation)
		}
		return out, &failure
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, transportError(mutation)
	}
	return out, nil
}

func tracePeer(ctx context.Context, cancel context.CancelFunc, sending *atomic.Bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn, ok := info.Conn.(*tls.Conn)
			if !ok || nodeproto.PeerDeadline(conn.ConnectionState().VerifiedChains).IsZero() {
				cancel()
				return
			}
			// Once a verified connection is available a partial write may
			// have happened, even if net/http cannot confirm delivery.
			sending.Store(true)
		},
	})
}

func watchAuthority(done <-chan struct{}, expiry time.Time, revoke func(), check func(context.Context) error) {
	var checkAt, expires <-chan time.Time
	if check != nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		checkAt = ticker.C
	}
	if !expiry.IsZero() {
		timer := time.NewTimer(time.Until(expiry))
		defer timer.Stop()
		expires = timer.C
	}
	for {
		select {
		case <-done:
			return
		case <-expires:
			revoke()
			return
		case <-checkAt:
			ctx, stop := context.WithTimeout(context.Background(), time.Second)
			err := check(ctx)
			stop()
			if err != nil {
				revoke()
				return
			}
		}
	}
}

func requestMutates(path string, in any) bool {
	if method, ok := strings.CutPrefix(path, nodeproto.WorkerPath+"network-transfer/"); ok {
		return workerclient.NetworkTransferMethod(method) && method != workerclient.CheckReady
	}
	if method, ok := strings.CutPrefix(path, nodeproto.WorkerPath+"policy/"); ok {
		return !workerclient.LifecycleReadOnly(method)
	}
	switch path {
	case nodeproto.MigrationStepPath, nodeproto.MigrationSendPath, nodeproto.SubmitPowerPath, nodeproto.SubmitLaunchPath, nodeproto.SubmitBootEnvironmentPath,
		nodeproto.SubmitForkPath, nodeproto.SubmitStatePointPath,
		nodeproto.RetryForkPath, nodeproto.CancelForkPath, nodeproto.GuestExecPath, nodeproto.GuestUploadPath,
		nodeproto.VolumeApplyPath, nodeproto.SetGatePath, nodeproto.BackupReleasePath,
		nodeproto.WorkerPath + "resize", nodeproto.WorkerPath + "set-cpu-limit", nodeproto.WorkerPath + "release-statepoint",
		nodeproto.WorkerPath + "disk-backup", nodeproto.WorkerPath + "bucket-configure",
		nodeproto.WorkerPath + "network-memberships", nodeproto.WorkerPath + "egress-allowlist/apply", nodeproto.WorkerPath + "network-transfer-reserve",
		nodeproto.WorkerPath + "host-bound-delivery", nodeproto.OverlayRoutesPath, nodeproto.OverlayFencePath:
		return true
	case nodeproto.WorkerPath + "packet-rule":
		rule, ok := in.(nodeproto.PacketRule)
		return ok && rule.Rule.Enabled != nil
	default:
		return false
	}
}

func transportError(uncertain bool) error {
	if uncertain {
		return &nodeproto.Failure{Code: nodeproto.CodeUnknown}
	}
	return &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
}

func marshalEnvelope[T any](c *Client, node nodeproto.NodeIdentity, scope nodeproto.Route, in T, limit int) ([]byte, error) {
	raw, err := json.Marshal(nodeproto.Envelope[T]{Protocol: nodeproto.Version, Authority: c.authority, Node: node, Route: scope, Request: in})
	if err != nil || (limit > 0 && len(raw) > limit) {
		return nil, &nodeproto.Failure{Code: nodeproto.CodeInvalid}
	}
	return raw, nil
}

func (c *Client) postStream(ctx context.Context, cancel context.CancelFunc, path, contentType string, body io.Reader,
	check func(context.Context) error, uncertainOnErr, watchEarly bool) (*http.Response, error) {
	var sending atomic.Bool
	req, err := http.NewRequestWithContext(tracePeer(ctx, cancel, &sending), http.MethodPost, c.endpoint+path, body)
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", contentType)
	if watchEarly && check != nil {
		go watchAuthority(ctx.Done(), time.Time{}, cancel, check)
	}
	res, err := c.stream.Do(req)
	if err != nil {
		return nil, transportError(uncertainOnErr && sending.Load())
	}
	if res.TLS == nil || nodeproto.PeerDeadline(res.TLS.VerifiedChains).IsZero() {
		res.Body.Close()
		return nil, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		var failure nodeproto.Failure
		if json.NewDecoder(io.LimitReader(res.Body, nodeproto.ControlReplyLimit)).Decode(&failure) == nil && failure.Code != "" {
			return nil, &failure
		}
		return nil, transportError(uncertainOnErr)
	}
	return res, nil
}

func decodeWorkerResult[T any](body io.Reader, uncertainOnErr bool) (nodeproto.WorkerResult[T], error) {
	var result nodeproto.WorkerResult[T]
	if err := json.NewDecoder(io.LimitReader(body, nodeproto.ControlReplyLimit)).Decode(&result); err != nil {
		return result, transportError(uncertainOnErr)
	}
	return result, nil
}

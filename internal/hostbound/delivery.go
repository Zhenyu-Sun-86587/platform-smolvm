// Package hostbound delivers version-bound credentials at an approved TLS origin.
package hostbound

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

const requestLimit = 16 << 20
const responseLimit = 64 << 20
const headerLimit = 128 << 10
const deliveryValueLimit = 512 << 10

const LeaseDuration = 15 * time.Minute

type Binding struct {
	Ref         string   `json:"secret_ref"`
	Version     int64    `json:"version"`
	Placeholder string   `json:"placeholder"`
	Domains     []string `json:"domains"`
	Parts       []string `json:"replace_in"`
	Value       []byte   `json:"value"`
}

type Endpoint struct {
	HTTPPort  uint16 `json:"http_port"`
	HTTPSPort uint16 `json:"https_port"`
	Token     string `json:"token"`
}

type Delivery struct {
	Endpoint
	CA       string
	tls      *http.Server
	http     *http.Server
	hosts    []string
	client   *http.Client
	policy   context.Context
	revoke   context.CancelFunc
	mu       sync.RWMutex
	current  []Binding
	deadline time.Time
	timer    *time.Timer
	closed   bool
}

func Open(bindings []Binding, upstream *http.Transport) (*Delivery, error) {
	hosts, err := checkBindings(bindings)
	if err != nil {
		return nil, err
	}
	certs, ca, err := issuer(hosts)
	if err != nil {
		return nil, errors.New("cannot issue the Worker host-bound CA")
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, errors.New("cannot authorize the Worker host-bound listener")
	}
	httpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("cannot listen for host-bound HTTP")
	}
	tlsListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		_ = httpListener.Close()
		return nil, errors.New("cannot listen for host-bound HTTPS")
	}
	if upstream == nil {
		upstream = http.DefaultTransport.(*http.Transport).Clone()
		upstream.Proxy = nil
		upstream.DialContext = publicDial
	}
	upstream.DisableCompression = true
	upstream.TLSHandshakeTimeout = 8 * time.Second
	upstream.ResponseHeaderTimeout = 20 * time.Second
	d := &Delivery{
		Endpoint: Endpoint{Token: hex.EncodeToString(token[:]),
			HTTPPort: uint16(httpListener.Addr().(*net.TCPAddr).Port), HTTPSPort: uint16(tlsListener.Addr().(*net.TCPAddr).Port)},
		CA: ca, hosts: hosts, current: copyBindings(bindings),
		client: &http.Client{Transport: upstream,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	d.policy, d.revoke = context.WithCancel(context.Background())
	d.deadline = time.Now().Add(LeaseDuration)
	d.timer = time.AfterFunc(LeaseDuration, d.expire)
	server := func(handler http.HandlerFunc) *http.Server {
		return &http.Server{Handler: handler, ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 25 * time.Second,
			IdleTimeout: 15 * time.Second, MaxHeaderBytes: headerLimit}
	}
	d.http, d.tls = server(d.forward), server(d.forward)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			host := strings.ToLower(hello.ServerName)
			cert := certs[host]
			if cert == nil {
				cert = certs[wildcardHost(host)]
			}
			if cert == nil {
				return nil, errors.New("host-bound TLS requires an approved server name")
			}
			return cert, nil
		}}
	go func() { _ = d.http.Serve(&authorizedListener{Listener: httpListener, token: token}) }()
	go func() {
		_ = d.tls.Serve(tls.NewListener(&authorizedListener{Listener: tlsListener, token: token}, tlsConfig))
	}()
	return d, nil
}

func (d *Delivery) HasHosts(hosts []string) bool {
	return slices.Equal(d.hosts, hosts)
}

func (d *Delivery) Update(bindings []Binding) (bool, error) {
	hosts, err := checkBindings(bindings)
	if err != nil || !slices.Equal(hosts, d.hosts) {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false, errors.New("host-bound delivery was closed")
	}
	d.deadline = time.Now().Add(LeaseDuration)
	d.timer.Reset(LeaseDuration)
	if !slices.EqualFunc(d.current, bindings, func(a, b Binding) bool {
		return a.Ref == b.Ref && a.Version == b.Version && a.Placeholder == b.Placeholder &&
			slices.Equal(a.Domains, b.Domains) && slices.Equal(a.Parts, b.Parts) && bytes.Equal(a.Value, b.Value)
	}) {
		d.revoke()
		d.policy, d.revoke = context.WithCancel(context.Background())
		erase(d.current)
		d.current = copyBindings(bindings)
	}
	return true, nil
}

func (d *Delivery) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if remaining := time.Until(d.deadline); remaining > 0 {
		d.timer.Reset(remaining)
		return
	}
	d.revoke()
	erase(d.current)
	d.current = nil
}

func (d *Delivery) Close() {
	_ = d.tls.Close()
	_ = d.http.Close()
	d.client.CloseIdleConnections()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.timer.Stop()
	d.revoke()
	erase(d.current)
	d.current = nil
}

type authorizedListener struct {
	net.Listener
	token [32]byte
}

func (l *authorizedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var token [32]byte
		_, err = io.ReadFull(conn, token[:])
		_ = conn.SetReadDeadline(time.Time{})
		if err == nil && subtle.ConstantTimeCompare(token[:], l.token[:]) == 1 {
			return conn, nil
		}
		_ = conn.Close()
	}
}

func copyBindings(input []Binding) []Binding {
	out := make([]Binding, len(input))
	copy(out, input)
	for i := range out {
		out[i].Domains = slices.Clone(out[i].Domains)
		out[i].Parts = slices.Clone(out[i].Parts)
		out[i].Value = bytes.Clone(out[i].Value)
	}
	return out
}

func erase(bindings []Binding) {
	for i := range bindings {
		clear(bindings[i].Value)
	}
}

func Validate(bindings []Binding) error {
	_, err := checkBindings(bindings)
	return err
}

func checkBindings(bindings []Binding) ([]string, error) {
	if len(bindings) == 0 || len(bindings) > 32 {
		return nil, errors.New("host-bound delivery requires one to 32 bindings")
	}
	seen := make(map[string]bool)
	domains := make(map[string]bool)
	totalValues := 0
	for _, binding := range bindings {
		ref, err := hex.DecodeString(binding.Ref)
		_, placeholderErr := hex.DecodeString(strings.TrimPrefix(binding.Placeholder, "SMOLVM_SECRET_"))
		if err != nil || placeholderErr != nil || len(ref) != 32 || binding.Version < 1 || len(binding.Placeholder) != 78 ||
			!strings.HasPrefix(binding.Placeholder, "SMOLVM_SECRET_") || seen[binding.Placeholder] ||
			len(binding.Value) == 0 || len(binding.Value) > 32768 || len(binding.Domains) == 0 || len(binding.Domains) > 32 ||
			len(binding.Parts) == 0 || len(binding.Parts) > 3 {
			return nil, errors.New("invalid host-bound sealed binding")
		}
		totalValues += len(binding.Value)
		if totalValues > deliveryValueLimit {
			return nil, errors.New("combined host-bound values exceed the Worker transport limit")
		}
		seen[binding.Placeholder] = true
		for _, host := range binding.Domains {
			if !ValidHostPattern(host) {
				return nil, errors.New("host-bound delivery requires a DNS name or a wildcard below a registrable domain")
			}
			domains[host] = true
		}
		for _, part := range binding.Parts {
			if part != "url" && part != "headers" && part != "body" {
				return nil, errors.New("invalid host-bound replacement part")
			}
		}
	}
	if len(domains) > 32 {
		return nil, errors.New("host-bound delivery supports up to 32 destinations per execution")
	}
	out := make([]string, 0, len(domains))
	for host := range domains {
		out = append(out, host)
	}
	slices.Sort(out)
	return out, nil
}

func ValidHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || strings.HasSuffix(host, ".private") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func ValidHostPattern(pattern string) bool {
	base, wildcard := strings.CutPrefix(pattern, "*.")
	if !ValidHost(base) {
		return false
	}
	if !wildcard {
		return true
	}
	_, err := publicsuffix.EffectiveTLDPlusOne(base)
	return len(pattern) <= 253 && err == nil
}

func wildcardHost(host string) string {
	_, suffix, ok := strings.Cut(host, ".")
	if !ok || !ValidHost(host) {
		return ""
	}
	return "*." + suffix
}

func coversHost(patterns []string, host string) bool {
	return slices.Contains(patterns, host) || slices.Contains(patterns, wildcardHost(host))
}

func DNSConstraints(patterns []string) []string {
	constraints := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		constraints = append(constraints, strings.TrimPrefix(pattern, "*"))
	}
	slices.Sort(constraints)
	return slices.Compact(constraints)
}

func publicDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !ValidHost(host) {
		return nil, errors.New("invalid host-bound upstream")
	}
	answers, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, errors.New("could not resolve host-bound upstream")
	}
	var dialer net.Dialer
	for _, address := range answers {
		address = address.Unmap()
		if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() ||
			address.IsLinkLocalUnicast() || nonPublic(address) {
			continue
		}
		if conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("could not connect to the public host-bound upstream")
}

func nonPublic(address netip.Addr) bool {
	for _, cidr := range []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	} {
		if cidr.Contains(address) {
			return true
		}
	}
	return false
}

func issuer(hosts []string) (map[string]*tls.Certificate, string, error) {
	now := time.Now()
	template := func(serial int64) *x509.Certificate {
		return &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Minute),
			NotAfter: now.Add(7 * 24 * time.Hour), BasicConstraintsValid: true}
	}
	ca := template(1)
	ca.Subject = pkix.Name{CommonName: "Sandbox Worker host-bound delivery"}
	ca.IsCA, ca.MaxPathLenZero = true, true
	ca.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature
	ca.PermittedDNSDomainsCritical = true
	ca.PermittedDNSDomains = DNSConstraints(hosts)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	certs := make(map[string]*tls.Certificate, len(hosts))
	for i, host := range hosts {
		leaf := template(int64(2 + i))
		leaf.DNSNames = []string{host}
		leaf.KeyUsage = x509.KeyUsageDigitalSignature
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, "", err
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, key)
		if err != nil {
			return nil, "", err
		}
		certs[host] = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey}
	}
	return certs, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})), nil
}

func (d *Delivery) forward(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(r.Host)
	if explicit, port, err := net.SplitHostPort(host); err == nil {
		expected := "80"
		if r.TLS != nil {
			expected = "443"
		}
		if port != expected {
			http.Error(w, "host-bound request authority refused", http.StatusForbidden)
			return
		}
		host = explicit
	}
	if !coversHost(d.hosts, host) || r.URL.IsAbs() || r.URL.Host != "" ||
		r.Method == http.MethodConnect || r.Header.Get("Upgrade") != "" ||
		(r.TLS != nil && !strings.EqualFold(r.TLS.ServerName, host)) {
		http.Error(w, "host-bound request authority refused", http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Host, out.Host = host, host
	out.URL.Scheme = "http"
	stripHop(out.Header)
	out.Trailer = nil
	if r.TLS == nil {
		d.exchange(w, out, nil)
		return
	}

	out.URL.Scheme = "https"
	d.mu.RLock()
	if d.closed || !time.Now().Before(d.deadline) {
		d.mu.RUnlock()
		http.Error(w, "the Worker host-bound delivery lease expired", http.StatusServiceUnavailable)
		return
	}
	var bindings []Binding
	for _, binding := range d.current {
		if coversHost(binding.Domains, host) {
			binding.Value = bytes.Clone(binding.Value)
			bindings = append(bindings, binding)
		}
	}
	policy := d.policy
	d.mu.RUnlock()
	defer erase(bindings)
	requestCtx, cancel := context.WithCancel(out.Context())
	defer cancel()
	stopRevocation := context.AfterFunc(policy, cancel)
	defer stopRevocation()
	out = out.WithContext(requestCtx)

	target := r.URL.RequestURI()
	var overLimit bool
	for _, binding := range bindings {
		if slices.Contains(binding.Parts, "url") {
			encoded := strings.ReplaceAll(url.QueryEscape(string(binding.Value)), "+", "%20")
			if !replacementFits(len(target), strings.Count(target, binding.Placeholder), len(binding.Placeholder), len(encoded), headerLimit) {
				overLimit = true
				break
			}
			target = strings.ReplaceAll(target, binding.Placeholder, encoded)
		}
		if slices.Contains(binding.Parts, "headers") &&
			!replaceHeaders(out.Header, binding.Placeholder, string(binding.Value)) {
			overLimit = true
			break
		}
	}
	if overLimit {
		http.Error(w, "host-bound substituted request metadata exceeds the limit", http.StatusRequestHeaderFieldsTooLarge)
		return
	}
	targetURL, err := url.ParseRequestURI(target)
	if err != nil || targetURL.IsAbs() || targetURL.Host != "" || strings.HasPrefix(target, "//") {
		http.Error(w, "host-bound request URL cannot be substituted", http.StatusBadRequest)
		return
	}
	out.URL.Path, out.URL.RawPath, out.URL.RawQuery = targetURL.Path, targetURL.RawPath, targetURL.RawQuery
	out.Header.Set("Accept-Encoding", "identity")
	out.Header.Del("Range")
	out.Header.Del("If-Range")
	if r.Body != nil && r.ContentLength <= requestLimit &&
		slices.ContainsFunc(bindings, func(binding Binding) bool { return slices.Contains(binding.Parts, "body") }) {
		if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
			http.Error(w, "host-bound request body encoding unsupported", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, requestLimit+1))
		if err != nil || len(body) > requestLimit {
			http.Error(w, "host-bound request body limit exceeded", http.StatusRequestEntityTooLarge)
			return
		}
		defer clear(body)
		for _, binding := range bindings {
			if slices.Contains(binding.Parts, "body") {
				placeholder := []byte(binding.Placeholder)
				count := bytes.Count(body, placeholder)
				if !replacementFits(len(body), count, len(placeholder), len(binding.Value), requestLimit) {
					http.Error(w, "host-bound substituted body limit exceeded", http.StatusRequestEntityTooLarge)
					return
				}
				if count != 0 {
					replaced := bytes.ReplaceAll(body, placeholder, binding.Value)
					clear(body)
					body = replaced
				}
			}
		}
		defer clear(body)
		out.Header.Del("Content-Length")
		out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	d.exchange(w, out, bindings)
}

func (d *Delivery) exchange(w http.ResponseWriter, out *http.Request, bindings []Binding) {
	duration := LeaseDuration
	if len(bindings) == 0 {
		duration = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(out.Context(), duration)
	defer cancel()
	upstream, err := d.client.Do(out.WithContext(ctx))
	if err != nil {
		http.Error(w, "host-bound upstream connection or TLS verification failed", http.StatusBadGateway)
		return
	}
	defer upstream.Body.Close()
	stripHop(upstream.Header)
	controller := http.NewResponseController(w)
	if len(bindings) == 0 {
		_ = controller.SetWriteDeadline(time.Now().Add(duration))
		copyHeaders(w.Header(), upstream.Header)
		w.WriteHeader(upstream.StatusCode)
		_, _ = io.Copy(w, upstream.Body)
		return
	}
	timer := time.AfterFunc(responseIdle, cancel)
	defer timer.Stop()
	source := io.LimitReader(idleResponseReader{source: upstream.Body, timer: timer}, responseLimit+1)
	body, decoder, err := decodeResponse(upstream, source)
	if err != nil {
		http.Error(w, "host-bound response encoding could not be verified", http.StatusBadGateway)
		return
	}
	if decoder != nil {
		defer decoder.Close()
	}
	for _, binding := range bindings {
		if !replaceHeaders(upstream.Header, string(binding.Value), binding.Placeholder) {
			http.Error(w, "host-bound scrubbed response headers exceed the limit", http.StatusBadGateway)
			return
		}
	}
	upstream.Header.Del("Content-Length")
	copyHeaders(w.Header(), upstream.Header)
	_ = controller.SetWriteDeadline(time.Now().Add(responseIdle))
	w.WriteHeader(upstream.StatusCode)
	_ = controller.Flush()
	if err := streamResponse(ctx, w, body, bindings); err != nil {
		// Some downstream bytes may already have been delivered. Terminate the
		// response so a truncated stream cannot look like a clean EOF.
		panic(http.ErrAbortHandler)
	}
}

func replacementFits(original, count, before, after, limit int) bool {
	difference := after - before
	if difference <= 0 {
		return original+count*difference <= limit
	}
	return original <= limit && count <= (limit-original)/difference
}

func replaceHeaders(headers http.Header, before, after string) bool {
	total := 0
	for key, values := range headers {
		for _, value := range values {
			total += len(key) + len(value) + 4
		}
	}
	for key, values := range headers {
		for i, value := range values {
			count := strings.Count(value, before)
			if !replacementFits(total, count, len(before), len(after), headerLimit) {
				return false
			}
			if count != 0 {
				total += count * (len(after) - len(before))
				values[i] = strings.ReplaceAll(value, before, after)
			}
		}
		headers[key] = values
	}
	return true
}

func stripHop(headers http.Header) {
	for _, connection := range headers.Values("Connection") {
		for _, key := range strings.Split(connection, ",") {
			headers.Del(strings.TrimSpace(key))
		}
	}
	for _, key := range []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		headers.Del(key)
	}
}

func copyHeaders(dst, from http.Header) {
	for key, values := range from {
		dst[key] = values
	}
}

package hostbound

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSelectedTLSDeliveryVerifiesOriginAndRotatesWithoutExposure(t *testing.T) {
	t.Run("exact", func(t *testing.T) { testSelectedTLSDelivery(t, "approved.example", "approved.example") })
	t.Run("subdomain", func(t *testing.T) { testSelectedTLSDelivery(t, "api.approved.example", "*.approved.example") })
}

func testSelectedTLSDelivery(t *testing.T, domain, pattern string) {
	placeholder := "SMOLVM_SECRET_" + strings.Repeat("a", 64)
	secret := "exact.+&/ secret-value"
	type request struct{ query, header, body string }
	requests := make(chan request, 8)
	read := func(r *http.Request) request {
		body, _ := io.ReadAll(r.Body)
		return request{r.URL.Query().Get("value"), r.Header.Get("X-Fixture"), string(body)}
	}
	certs, ca, err := issuer([]string{domain})
	if err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := read(r)
		requests <- m
		w.Header().Set("X-Origin", m.header)
		w.Header().Set("Content-Encoding", "gzip")
		zip := gzip.NewWriter(w)
		_, _ = io.WriteString(zip, m.body)
		_ = zip.Close()
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{*certs[domain]}}
	origin.StartTLS()
	defer origin.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- read(r)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer plain.Close()
	origins := x509.NewCertPool()
	if !origins.AppendCertsFromPEM([]byte(ca)) {
		t.Fatal("invalid origin fixture CA")
	}
	var dialer net.Dialer
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: origins},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			target := origin.Listener.Addr()
			if port == "80" {
				target = plain.Listener.Addr()
			}
			return dialer.DialContext(ctx, network, target.String())
		}}
	binding := Binding{
		Ref: strings.Repeat("b", 64), Version: 2, Placeholder: placeholder, Domains: []string{pattern},
		Parts: []string{"url", "headers", "body"}, Value: []byte(secret),
	}
	proxy, err := Open([]Binding{binding}, transport)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	token, err := hex.DecodeString(proxy.Token)
	if err != nil {
		t.Fatal(err)
	}
	connect := func(roots *x509.CertPool) *http.Client {
		t.Helper()
		return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				target := proxy.HTTPSPort
				if port == "80" {
					target = proxy.HTTPPort
				}
				conn, err := dialer.DialContext(ctx, network, (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(target)}).String())
				if err != nil {
					return nil, err
				}
				if _, err := conn.Write(token); err != nil {
					_ = conn.Close()
					return nil, err
				}
				return conn, nil
			}}}
	}
	guestRoots := x509.NewCertPool()
	if !guestRoots.AppendCertsFromPEM([]byte(proxy.CA)) {
		t.Fatal("invalid Guest fixture CA")
	}
	client := connect(guestRoots)
	defer client.CloseIdleConnections()
	call := func(scheme, host string) (*http.Response, error) {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, scheme+"://"+domain+"/?value="+placeholder, strings.NewReader(placeholder))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			r.Host = host
		}
		r.Header.Set("X-Fixture", placeholder)
		return client.Do(r)
	}
	verified := func() request {
		t.Helper()
		resp, err := call("https", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("X-Origin") != placeholder || string(body) != placeholder {
			t.Fatalf("unexpected Guest TLS response %d header=%q body=%q error=%v", resp.StatusCode, resp.Header.Get("X-Origin"), body, err)
		}
		return <-requests
	}
	if got := verified(); got != (request{secret, secret, secret}) {
		t.Fatalf("controlled TLS origin saw incorrect replacement: %+v", got)
	}
	if pattern != domain {
		for _, rejected := range []string{"approved.example", "deep.api.approved.example", "api.not-approved.example"} {
			resp, err := client.Get("https://" + rejected)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("unapproved host %q completed its TLS connection", rejected)
			}
		}
		select {
		case got := <-requests:
			t.Fatalf("unapproved TLS request reached the origin: %+v", got)
		default:
		}
	}
	binding.Ref, binding.Version, binding.Value = strings.Repeat("c", 64), 3, []byte("rotated-value")
	binding.Parts = []string{"headers", "body"}
	if updated, err := proxy.Update([]Binding{binding}); err != nil || !updated {
		t.Fatalf("rotate failed: %v", err)
	}
	if got := verified(); got != (request{placeholder, "rotated-value", "rotated-value"}) {
		t.Fatalf("controlled TLS origin saw incorrect rotation: %+v", got)
	}
	response, err := call("http", "")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got := <-requests; got != (request{placeholder, placeholder, placeholder}) {
		t.Fatalf("ordinary HTTP was mutated: %+v", got)
	}
	response, err = call("https", "unapproved.example")
	if err != nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched TLS and HTTP host accepted: %v", err)
	}
	response.Body.Close()
	untrusted := connect(x509.NewCertPool())
	defer untrusted.CloseIdleConnections()
	if response, err := untrusted.Get("https://" + domain); err == nil {
		response.Body.Close()
		t.Fatal("Guest without the scoped CA unexpectedly accepted the certificate")
	}
	if len(requests) != 0 {
		t.Fatal("denied request reached the controlled origin")
	}
}

func TestHostBoundPatternRequiresARegistrableDomain(t *testing.T) {
	for _, pattern := range []string{"*.com", "*.co.uk", "*.github.io", "a.*.example", "*.*.example", "*.127.0.0.1"} {
		if ValidHostPattern(pattern) {
			t.Errorf("accepted unsafe pattern %q", pattern)
		}
	}
	if !ValidHostPattern("*.example.co.uk") || !ValidHostPattern("api.example.co.uk") {
		t.Fatal("a single wildcard or an exact name below a registrable domain should be allowed")
	}
}

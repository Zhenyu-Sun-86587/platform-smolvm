package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/brand"
)

func decodeCertPin(pin string) ([]byte, error) {
	if len(pin) != 2*sha256.Size || strings.ToLower(pin) != pin {
		return nil, errors.New("cert_sha256 must contain 64 lowercase hexadecimal characters")
	}
	raw, err := hex.DecodeString(pin)
	if err != nil {
		return nil, errors.New("invalid hexadecimal cert_sha256")
	}
	return raw, nil
}

func platformHTTPClient(base *url.URL, caFile, certSHA256 string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if certSHA256 != "" {
		if base.Scheme != "https" {
			return nil, errors.New("certificate pinning requires an HTTPS origin")
		}
		expected, err := decodeCertPin(certSHA256)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The exact leaf certificate replaces CA and hostname verification.
			InsecureSkipVerify: true,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return errors.New("server presented no TLS certificate")
				}
				digest := sha256.Sum256(rawCerts[0])
				if subtle.ConstantTimeCompare(digest[:], expected) != 1 {
					return errors.New("server TLS certificate does not match the pinned SHA-256 fingerprint")
				}
				return nil
			},
		}
	} else if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("CA file does not contain any certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func (c *client) confirmLoginCertificate(cmd *cobra.Command, base *url.URL, cause error) error {
	var rejected *tls.CertificateVerificationError
	if c.certSHA256 != "" || !errors.As(cause, &rejected) || len(rejected.UnverifiedCertificates) == 0 {
		return cause
	}
	leaf := rejected.UnverifiedCertificates[0]
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	selfSigned := bytes.Equal(leaf.RawIssuer, leaf.RawSubject) && leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil
	// Security.framework can return a localized trust failure as plain text.
	// Limit this fallback to certificate verification errors from TLS.
	reason := strings.ToLower(rejected.Err.Error())
	untrusted := errors.As(cause, &unknown) || strings.Contains(reason, "certificate is not trusted") || strings.Contains(reason, "untrusted root")
	if !untrusted && !(selfSigned && errors.As(cause, &hostname)) {
		return cause
	}

	// Inspect a second, credential-free handshake. Normal verification stays
	// enabled: Go exposes the peer's chain even when verification fails.
	port := base.Port()
	if port == "" {
		port = "443"
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()
	dialer := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: base.Hostname()}}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(base.Hostname(), port))
	if conn != nil {
		conn.Close()
	}
	var probe *tls.CertificateVerificationError
	if !errors.As(err, &probe) || len(probe.UnverifiedCertificates) == 0 || !leaf.Equal(probe.UnverifiedCertificates[0]) {
		return fmt.Errorf("could not confirm the server certificate fingerprint: %w", cause)
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(leaf.Raw))
	description := "uses a TLS certificate from an untrusted authority"
	if selfSigned {
		description = "uses a self-signed TLS certificate"
	}
	message := fmt.Sprintf("%s %s.\nSHA-256: %s\nCompare this fingerprint with your server before approving it.\nTip: You can also copy a one-time Pair Code from Web Console -> Settings -> Devices and run: %s pair <code>", base, description, fingerprint, brand.Command)
	input, output, interactive := commandTerminal(cmd)
	if !interactive || c.jsonOutput {
		return errors.New(message)
	}
	fmt.Fprintln(output, message)
	answer, err := newLineEditor(cmd.Context(), input, output).read("Trust and pin this certificate fingerprint (SHA-256: " + fingerprint + ")? [y/N]: ")
	if err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "yes", "y":
		c.certSHA256 = fingerprint
		if c.http != nil {
			c.http.CloseIdleConnections()
			c.http = nil
		}
		return nil
	default:
		return errors.New("certificate trust declined")
	}
}

package platformapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
)

func namedHTTPSHost(machine, name, domain string) string {
	host := lifecycle.SanitizeGuestHostname(name) + "." + lifecycle.SanitizeGuestHostname(machine) + "." + domain
	if domain == "" || !config.DNSHostname(host) {
		return ""
	}
	return host
}

func (s *Server) publishedNamedHTTPS(ctx context.Context, host string) (service, bool) {
	label, ok := strings.CutSuffix(host, "."+s.Config.Gateway.AppsDomain)
	if !ok || strings.Count(label, ".") != 1 {
		return service{}, false
	}
	v, err := s.httpServiceForHost(ctx, host)
	return v, err == nil
}

func (s *Server) namedHTTPSCertificate(hello *tls.ClientHelloInfo, service service, configured *x509.Certificate) (*tls.Certificate, error) {
	host := service.PublicHost
	if configured != nil && configured.VerifyHostname(host) == nil {
		return nil, nil
	}
	if issuer, ok := s.ingress.namedIssuer.(acmeDomainIssuer); ok {
		return issuer.manager.GetCertificate(hello)
	}
	if cached, ok := s.ingress.namedCertificates.Load(host); ok {
		v := cached.(liveDomainCertificate)
		if v.ID == service.ID && v.Certificate.Leaf.NotAfter.After(time.Now().Add(time.Hour)) {
			return v.Certificate, nil
		}
	}
	cert, err := s.ingress.namedIssuer.certificate(hello.Context(), host)
	if err != nil {
		return nil, err
	}
	s.ingress.namedCertificates.Store(host, liveDomainCertificate{ID: service.ID, Certificate: cert})
	return cert, nil
}

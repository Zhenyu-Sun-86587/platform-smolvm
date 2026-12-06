package platformapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"sandbox-platform/internal/config"
)

func domainWildcardProbe(domain domainBinding) string {
	return "df-check-" + strings.TrimPrefix(domain.ID, "domain_") + "." + domain.Host
}

func (s *Server) customProxyCertificate(hello *tls.ClientHelloInfo, proxy service, parent domainBinding, configured *x509.Certificate, resolver domainResolver) (*tls.Certificate, error) {
	if err := s.verifyCustomProxyDNS(hello.Context(), resolver, parent, proxy.PublicHost); err != nil {
		return nil, err
	}
	if slices.Equal(hello.SupportedProtos, []string{acme.ALPNProto}) {
		return s.ingress.domainIssuer.challenge(hello)
	}
	return s.namedHTTPSCertificate(hello, proxy, configured, s.ingress.domainIssuer)
}

func (s *Server) verifyCustomProxyDNS(ctx context.Context, resolver domainResolver, domain domainBinding, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	entrance := s.machineWebHost(ctx, domain.MachineID)
	target, err := resolver.LookupCNAME(ctx, host+".")
	if entrance == "" || err != nil || !strings.EqualFold(target, entrance+".") {
		return errors.New("the proxy subdomain does not resolve to the machine entrance")
	}
	return nil
}

func (s *Server) customProxyForHost(ctx context.Context, host string) (service, domainBinding, bool) {
	var empty service
	if s.ingress.domainIssuer == nil || !config.DNSHostname(host) {
		return empty, domainBinding{}, false
	}
	label, parent, subdomain := strings.Cut(host, ".")
	if !subdomain {
		return empty, domainBinding{}, false
	}
	binding, active := s.activeDomain(ctx, parent)
	if !active || !binding.ProxySubdomains {
		return empty, domainBinding{}, false
	}
	if _, err := s.domainByHost(ctx, host); !errors.Is(err, sql.ErrNoRows) {
		return empty, domainBinding{}, false
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+serviceCols+` FROM services
		WHERE machine_id=? AND enabled=1 AND kind IN ('http','https')
		AND substr(public_host,1,instr(public_host,'.')-1)=? LIMIT 2`, binding.MachineID, label)
	if err != nil {
		return empty, domainBinding{}, false
	}
	defer rows.Close()
	if !rows.Next() {
		return empty, domainBinding{}, false
	}
	target, err := readService(rows)
	if err != nil || rows.Next() || rows.Err() != nil {
		return empty, domainBinding{}, false
	}
	target.PublicHost = host
	return target, binding, true
}

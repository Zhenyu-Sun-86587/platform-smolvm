package platformapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type domainBinding struct {
	ID, MachineID, Host, State, ErrorStage, Reason, RenewalStatus string
	Revision, ExpiresAt, CheckedAt                                int64
	ProxySubdomains                                               bool
}

const domainFields = "domain_id,machine_id,host,state,error_stage,reason,renewal_status,revision,expires_at,checked_at,proxy_subdomains"

func readDomain(r row) (domainBinding, error) {
	var d domainBinding
	err := r.Scan(&d.ID, &d.MachineID, &d.Host, &d.State, &d.ErrorStage, &d.Reason, &d.RenewalStatus, &d.Revision, &d.ExpiresAt, &d.CheckedAt, &d.ProxySubdomains)
	return d, err
}

type domainDNSRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (s *Server) domainDNSRecords(entrance, host string, subdomains bool) []domainDNSRecord {
	if entrance == "" {
		return []domainDNSRecord{}
	}
	target := entrance + "."
	records := []domainDNSRecord{{Name: host, Type: "CNAME", Value: target}}
	if subdomains {
		records = append(records, domainDNSRecord{Name: "*." + host, Type: "CNAME", Value: target})
	}
	if s.Config.Gateway.Domains.Mode == "local_ca" {
		records = append(records, domainDNSRecord{Name: "_acme-challenge." + host, Type: "CNAME", Value: "_acme-challenge." + target})
	}
	return records
}

func (s *Server) domainByHost(ctx context.Context, host string) (domainBinding, error) {
	return readDomain(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+domainFields+` FROM machine_domains WHERE host=?
		AND EXISTS(SELECT 1 FROM machines WHERE id=machine_domains.machine_id AND deleted_at IS NULL)`, host))
}

type liveDomainCertificate struct {
	ID          string
	Certificate *tls.Certificate
}

func (s *Server) activeDomain(ctx context.Context, host string) (domainBinding, bool) {
	if s.ingress.domainIssuer == nil {
		return domainBinding{}, false
	}
	cert, ok := s.ingress.certificates.Load(host)
	if !ok {
		return domainBinding{}, false
	}
	deployed := cert.(liveDomainCertificate)
	d, err := s.domainByHost(ctx, host)
	return d, err == nil && d.State == "active" && d.ID == deployed.ID && domainCertificateCurrent(deployed.Certificate, time.Now())
}

func (s *Server) customHTTPSRequest(r *http.Request, host string) bool {
	if r.TLS == nil || !strings.EqualFold(r.TLS.ServerName, host) {
		return false
	}
	_, ok := s.activeDomain(r.Context(), host)
	if !ok {
		_, _, ok = s.customProxyForHost(r.Context(), host)
	}
	if !ok {
		_, ok = s.organizationWebHost(r.Context(), host)
	}
	return ok
}

func (s *Server) domainView(d domainBinding, entrance string) map[string]any {
	state := d.State
	stage, reason := d.ErrorStage, d.Reason
	if state == "active" {
		stored, ok := s.ingress.certificates.Load(d.Host)
		if s.ingress.domainIssuer == nil || !ok || stored.(liveDomainCertificate).ID != d.ID ||
			!domainCertificateCurrent(stored.(liveDomainCertificate).Certificate, time.Now()) {
			state, stage, reason = "pending_certificate", "proxy_load", "CERTIFICATE_NOT_LOADED"
		}
	}
	return map[string]any{"domain_id": d.ID, "host": d.Host, "revision": d.Revision,
		"state": state, "dns_records": s.domainDNSRecords(entrance, d.Host, d.ProxySubdomains), "proxy_subdomains": d.ProxySubdomains,
		"checked_at": ingressTime(d.CheckedAt), "expires_at": ingressTime(d.ExpiresAt),
		"error_stage": stage, "reason": reason, "renewal_status": d.RenewalStatus}
}

func (s *Server) domainViews(ctx context.Context, mid string) ([]map[string]any, error) {
	entrance := s.machineWebHost(ctx, mid)
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+domainFields+" FROM machine_domains WHERE machine_id=? ORDER BY host", mid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		d, err := readDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s.domainView(d, entrance))
	}
	return out, rows.Err()
}

func (s *Server) domainName(value string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(value, "."))
	management, err := url.Parse(s.Config.API.PublicOrigin)
	apps := s.Config.Gateway.AppsDomain
	if err != nil || !config.DNSHostname(host) || host == management.Hostname() || host == apps ||
		strings.HasSuffix(host, "."+apps) {
		return "", registry.ErrInvalid
	}
	return host, nil
}

func (s *Server) domainRoutes() {
	s.route("GET /v1/machines/{machine}/ingress/domains/{host}/plan", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionManage, mid); err != nil {
			return err
		}
		host, err := s.domainName(r.PathValue("host"))
		if err != nil {
			return err
		}
		m, err := s.DB.GetMachine(r.Context(), mid)
		if err != nil {
			return err
		}
		if m.DeletedAt != nil {
			return registry.ErrNotFound
		}
		if s.ingress.domainIssuer == nil {
			return &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "configure an ACME issuer or a constrained local domain CA"}
		}
		entrance := s.machineWebHost(r.Context(), mid)
		if entrance == "" {
			return registry.ErrNotFound
		}
		var subdomains bool
		if raw := r.URL.Query().Get("proxy_subdomains"); raw != "" {
			subdomains, err = strconv.ParseBool(raw)
			if err != nil || subdomains && len(host) > 251 {
				return registry.ErrInvalid
			}
		}
		return write(w, http.StatusOK, map[string]any{"host": host, "issuance": s.Config.Gateway.Domains.Mode,
			"dns_records": s.domainDNSRecords(entrance, host, subdomains), "proxy_subdomains": subdomains, "confirmation_required": true})
	})
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		s.route(method+" /v1/machines/{machine}/ingress/domains/{host}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			mid := r.PathValue("machine")
			if err := p.Authorize(auth.ActionManage, mid); err != nil {
				return err
			}
			host, err := s.domainName(r.PathValue("host"))
			if err != nil {
				return err
			}
			var req struct {
				Confirm         bool  `json:"confirm,omitempty"`
				ProxySubdomains *bool `json:"proxy_subdomains,omitempty"`
			}
			if err := decode(r, &req); err != nil {
				return err
			}
			var expected int64
			entrance := s.machineWebHost(r.Context(), mid)
			if r.Method == http.MethodDelete {
				expected, err = revision(r)
				if err != nil {
					return err
				}
			} else if s.ingress.domainIssuer == nil {
				return &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "configure an ACME issuer or a constrained local domain CA"}
			} else if entrance == "" {
				return registry.ErrNotFound
			} else if !req.Confirm {
				return &lifecycle.Failure{Code: "DOMAIN_CONFIRMATION_REQUIRED", Message: "review the required DNS records and confirm the domain"}
			}
			if req.ProxySubdomains != nil && *req.ProxySubdomains && len(host) > 251 {
				return registry.ErrInvalid
			}
			return s.mutate(w, r, p, req, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				if err := liveIngressMachine(ctx, tx, mid); err != nil {
					return registry.MutationResult{}, err
				}
				d, err := readDomain(tx.QueryRowContext(ctx, "SELECT "+domainFields+" FROM machine_domains WHERE host=?", host))
				switch {
				case err == nil && d.MachineID != mid:
					return registry.MutationResult{}, registry.ErrConflict
				case err != nil && !errors.Is(err, sql.ErrNoRows):
					return registry.MutationResult{}, err
				case r.Method == http.MethodDelete:
					if err != nil {
						return registry.MutationResult{}, err
					}
					if d.Revision != expected {
						return registry.MutationResult{}, registry.ErrRevision
					}
					_, err = tx.ExecContext(ctx, "DELETE FROM machine_domains WHERE domain_id=?", d.ID)
				case errors.Is(err, sql.ErrNoRows):
					var reserved bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_domains
						WHERE host=?1 OR host LIKE '%.'||?1 OR ?1 LIKE '%.'||host)`, host).Scan(&reserved); err != nil {
						return registry.MutationResult{}, err
					}
					if reserved {
						return registry.MutationResult{}, registry.ErrConflict
					}
					id, idErr := registry.NewID("domain_")
					if idErr != nil {
						return registry.MutationResult{}, idErr
					}
					d = domainBinding{ID: id, MachineID: mid, Host: host, Revision: 1, State: "pending_dns",
						ProxySubdomains: req.ProxySubdomains != nil && *req.ProxySubdomains}
					_, err = tx.ExecContext(ctx, "INSERT INTO machine_domains(host,machine_id,revision,domain_id,state,proxy_subdomains) VALUES(?,?,?,?,?,?)",
						host, mid, d.Revision, d.ID, d.State, d.ProxySubdomains)
				case req.ProxySubdomains != nil && d.ProxySubdomains != *req.ProxySubdomains:
					d.ProxySubdomains, d.Revision, d.State = *req.ProxySubdomains, d.Revision+1, "pending_dns"
					d.CheckedAt, d.ExpiresAt, d.Reason, d.ErrorStage, d.RenewalStatus = 0, 0, "", "", ""
					_, err = tx.ExecContext(ctx, `UPDATE machine_domains SET proxy_subdomains=?,revision=?,state=?,
						error_stage='',reason='',renewal_status='',checked_at=0,expires_at=0 WHERE domain_id=?`,
						d.ProxySubdomains, d.Revision, d.State, d.ID)
				}
				if err != nil {
					return registry.MutationResult{}, err
				}
				out := s.domainView(d, entrance)
				if r.Method == http.MethodDelete {
					out["deleted"] = true
				}
				err = registry.AppendEvent(ctx, tx, "machine", mid, "", map[string]any{"action": "custom_domain", "host": host, "deleted": r.Method == http.MethodDelete}, false)
				return registry.MutationResult{Response: lifecycle.JSON(out)}, err
			})
		})
	}
}

type domainIssuer interface {
	certificate(context.Context, string) (*tls.Certificate, error)
	challenge(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

func (s *Server) IngressTLS() (*tls.Config, error) {
	bot, err := loadBotVerifier(s.Config.Gateway.Bot)
	if err != nil {
		return nil, err
	}
	s.ingress.botVerifier = bot
	switch cfg := s.Config.Gateway.Domains; cfg.Mode {
	case "local_ca":
		issuer, err := loadLocalDomainCA(cfg)
		if err != nil {
			return nil, err
		}
		s.ingress.domainIssuer = issuer
	case "acme":
		cache := filepath.Join(s.Config.StateDir, "domain-acme")
		if err := os.MkdirAll(cache, 0700); err != nil {
			return nil, err
		}
		manager := &autocert.Manager{
			Prompt: autocert.AcceptTOS, Cache: autocert.DirCache(cache), Email: cfg.Email,
			Client: &acme.Client{DirectoryURL: cfg.DirectoryURL},
			HostPolicy: func(ctx context.Context, host string) error {
				if _, ok := s.publishedNamedHTTPS(ctx, host); ok && s.Config.Gateway.NamedServiceTLS.Mode == "" {
					return nil
				}
				if _, ok := s.organizationWebHost(ctx, host); ok && s.organizationCNAME(ctx, s.domainResolver(), host) {
					return nil
				}
				d, err := s.domainByHost(ctx, host)
				if err != nil || d.State != "pending_certificate" && d.State != "active" {
					if proxy, parent, ok := s.customProxyForHost(ctx, host); ok && s.verifyCustomProxyDNS(ctx, s.domainResolver(), parent, proxy.PublicHost) == nil {
						return nil
					}
					return errors.New("domain has no verified DNS binding")
				}
				return nil
			},
		}
		s.ingress.domainIssuer = acmeDomainIssuer{manager}
	}
	s.ingress.namedIssuer = s.ingress.domainIssuer
	if cfg := s.Config.Gateway.NamedServiceTLS; cfg.Mode == "local_ca" {
		issuer, err := loadLocalDomainCA(cfg)
		if err != nil {
			return nil, err
		}
		s.ingress.namedIssuer = issuer
	}
	if s.ingress.domainIssuer == nil && s.ingress.namedIssuer == nil {
		return nil, nil
	}
	var configured *x509.Certificate
	if raw, err := os.ReadFile(s.Config.API.TLSCert); err == nil {
		if first, _ := pem.Decode(raw); first != nil {
			configured, _ = x509.ParseCertificate(first.Bytes)
		}
	}
	s.ingress.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1", acme.ALPNProto},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			host := strings.ToLower(hello.ServerName)
			if !config.DNSHostname(host) {
				return nil, nil
			}
			if service, ok := s.publishedNamedHTTPS(hello.Context(), host); ok && s.ingress.namedIssuer != nil {
				if slices.Equal(hello.SupportedProtos, []string{acme.ALPNProto}) {
					return s.ingress.namedIssuer.challenge(hello)
				}
				return s.namedHTTPSCertificate(hello, service, configured, s.ingress.namedIssuer)
			}
			if proxy, parent, ok := s.customProxyForHost(hello.Context(), host); ok {
				return s.customProxyCertificate(hello, proxy, parent, configured, s.domainResolver())
			}
			if route, ok := s.organizationWebHost(hello.Context(), host); ok {
				ctx, cancel := context.WithTimeout(hello.Context(), 4*time.Second)
				defer cancel()
				if !s.organizationCNAME(ctx, s.domainResolver(), host) {
					return nil, errors.New("the hostname does not resolve to the organization's entrance")
				}
				if slices.Equal(hello.SupportedProtos, []string{acme.ALPNProto}) {
					return s.ingress.domainIssuer.challenge(hello)
				}
				return s.namedHTTPSCertificate(hello, route.certificateTarget(host), configured, s.ingress.domainIssuer)
			}
			if slices.Equal(hello.SupportedProtos, []string{acme.ALPNProto}) {
				d, err := s.domainByHost(hello.Context(), host)
				if s.ingress.domainIssuer == nil || err != nil || d.State != "pending_certificate" && d.State != "active" {
					return nil, errors.New("unknown ACME challenge domain")
				}
				return s.ingress.domainIssuer.challenge(hello)
			}
			if _, ok := s.activeDomain(hello.Context(), host); ok {
				if stored, found := s.ingress.certificates.Load(host); found {
					return stored.(liveDomainCertificate).Certificate, nil
				}
			}
			return nil, nil
		},
	}
	return s.ingress.tlsConfig, nil
}

type acmeDomainIssuer struct{ manager *autocert.Manager }

func (i acmeDomainIssuer) certificate(ctx context.Context, host string) (*tls.Certificate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return i.manager.GetCertificate(&tls.ClientHelloInfo{ServerName: host,
		SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
		SupportedCurves:  []tls.CurveID{tls.CurveP256}, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}})
}

func (i acmeDomainIssuer) challenge(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return i.manager.GetCertificate(hello)
}

type localDomainCA struct {
	issuer        tls.Certificate
	roots         *x509.CertPool
	intermediates *x509.CertPool
}

func loadLocalDomainCA(cfg config.DomainIngress) (*localDomainCA, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	if !leaf.IsCA || leaf.KeyUsage&x509.KeyUsageCertSign == 0 || len(leaf.PermittedDNSDomains) == 0 || !leaf.PermittedDNSDomainsCritical {
		return nil, errors.New("local domain issuer requires a DNS name-constrained intermediate")
	}
	cert.Leaf = leaf
	pem, err := os.ReadFile(cfg.RootFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid local domain root certificate")
	}
	chain := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		chain.AddCert(parsed)
	}
	paths, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: chain, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if err != nil {
		return nil, err
	}
	if len(paths[0]) < 2 {
		return nil, errors.New("local domain issuing certificate must be an intermediate, with a separate root")
	}
	chain.AddCert(leaf)
	return &localDomainCA{cert, roots, chain}, nil
}

var errDomainCertificateVerification = errors.New("certificate verification failed")

func (ca *localDomainCA) certificate(ctx context.Context, host string) (*tls.Certificate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 159))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: serial, DNSNames: []string{host}, NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(30 * 24 * time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if leaf.NotAfter.After(ca.issuer.Leaf.NotAfter) {
		leaf.NotAfter = ca.issuer.Leaf.NotAfter
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca.issuer.Leaf, &key.PublicKey, ca.issuer.PrivateKey)
	if err != nil {
		return nil, err
	}
	leaf, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: ca.roots, Intermediates: ca.intermediates}); err != nil {
		return nil, errDomainCertificateVerification
	}
	return &tls.Certificate{Certificate: append([][]byte{der}, ca.issuer.Certificate...), PrivateKey: key, Leaf: leaf}, nil
}

func (*localDomainCA) challenge(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return nil, errors.New("local domain issuer uses DNS record verification")
}

type domainResolver interface {
	LookupCNAME(context.Context, string) (string, error)
}

func (s *Server) domainResolver() domainResolver {
	if addr := s.Config.Gateway.Domains.DNSResolver; addr != "" {
		return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		}}
	}
	return net.DefaultResolver
}

func (s *Server) reconcileDomains(ctx context.Context) {
	for {
		changed, release := s.DB.Watch("events")
		hasDomains := s.reconcileDomainsOnce(ctx)
		wait := 30 * time.Second
		if hasDomains {
			wait = 5 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			release()
			return
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		release()
	}
}

func (s *Server) reconcileDomainsOnce(ctx context.Context) bool {
	s.ingress.namedCertificates.Range(func(key, value any) bool {
		host := key.(string)
		service, live := s.publishedNamedHTTPS(ctx, host)
		if !live {
			service, _, live = s.customProxyForHost(ctx, host)
		}
		if !live {
			if route, ok := s.organizationWebHost(ctx, host); ok {
				service, live = route.certificateTarget(host), true
			}
		}
		if !live || service.ID != value.(liveDomainCertificate).ID {
			s.ingress.namedCertificates.CompareAndDelete(key, value)
		}
		return true
	})
	_, _ = s.DB.DB().ExecContext(ctx, `DELETE FROM machine_domains WHERE machine_id IN
		(SELECT id FROM machines WHERE deleted_at IS NOT NULL)`)
	if s.ingress.domainIssuer == nil {
		return false
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+domainFields+" FROM machine_domains ORDER BY checked_at")
	if err != nil {
		return true
	}
	desired := map[string]domainBinding{}
	for rows.Next() {
		d, err := readDomain(rows)
		if err != nil {
			rows.Close()
			return true
		}
		desired[d.Host] = d
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return true
	}
	rows.Close()
	s.ingress.certificates.Range(func(key, value any) bool {
		d, found := desired[key.(string)]
		if !found || d.ID != value.(liveDomainCertificate).ID {
			s.ingress.certificates.Delete(key)
		}
		return true
	})

	resolver := s.domainResolver()
	hasOrgDomains := s.checkOrganizationDomains(ctx, resolver)
	for _, d := range desired {
		if ctx.Err() != nil {
			return true
		}
		if d.CheckedAt != 0 && time.Since(time.UnixMilli(d.CheckedAt)) < 15*time.Second {
			if _, loaded := s.ingress.certificates.Load(d.Host); loaded || d.State != "active" {
				continue
			}
		}
		s.reconcileDomain(ctx, resolver, d, time.Now())
	}
	return len(desired) > 0 || hasOrgDomains
}

func domainCertificateCurrent(cert *tls.Certificate, now time.Time) bool {
	return cert != nil && cert.Leaf != nil && !cert.Leaf.NotBefore.After(now) && cert.Leaf.NotAfter.After(now)
}

func (s *Server) setDomainState(ctx context.Context, d domainBinding) bool {
	result, err := s.DB.DB().ExecContext(ctx, `UPDATE machine_domains SET state=?,error_stage=?,reason=?,
		renewal_status=?,expires_at=?,checked_at=? WHERE domain_id=? AND revision=?
		AND EXISTS(SELECT 1 FROM machines WHERE id=machine_domains.machine_id AND deleted_at IS NULL)`,
		d.State, d.ErrorStage, d.Reason, d.RenewalStatus, d.ExpiresAt, d.CheckedAt, d.ID, d.Revision)
	if err != nil {
		return false
	}
	n, err := result.RowsAffected()
	return err == nil && n == 1
}

func (s *Server) reconcileDomain(ctx context.Context, resolver domainResolver, d domainBinding, now time.Time) {
	entrance := s.machineWebHost(ctx, d.MachineID)
	if entrance == "" {
		return
	}
	d.CheckedAt = now.UnixMilli()
	dnsContext, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for _, record := range s.domainDNSRecords(entrance, d.Host, d.ProxySubdomains) {
		name := record.Name
		if strings.HasPrefix(name, "*.") {
			name = domainWildcardProbe(d)
		}
		target, err := resolver.LookupCNAME(dnsContext, name+".")
		if err != nil || !strings.EqualFold(target, record.Value) {
			d.State, d.ErrorStage, d.Reason, d.RenewalStatus = "pending_dns", "dns", "DNS_CNAME_MISMATCH", ""
			d.ExpiresAt = 0
			if err != nil {
				d.Reason = "DNS_LOOKUP_FAILED"
			}
			if s.setDomainState(ctx, d) {
				s.ingress.certificates.Delete(d.Host)
			}
			return
		}
	}
	cancel()
	current, _ := s.ingress.certificates.Load(d.Host)
	var previous *tls.Certificate
	if c, ok := current.(liveDomainCertificate); ok && c.ID == d.ID && domainCertificateCurrent(c.Certificate, now) {
		previous = c.Certificate
	}
	if previous == nil {
		d.State, d.ErrorStage, d.Reason = "pending_certificate", "", ""
		if !s.setDomainState(ctx, d) {
			return
		}
	} else if _, local := s.ingress.domainIssuer.(*localDomainCA); local && previous.Leaf.NotAfter.Sub(now) > 7*24*time.Hour {
		d.State, d.ErrorStage, d.Reason, d.RenewalStatus = "active", "", "", "scheduled"
		s.setDomainState(ctx, d)
		return
	}
	cert, err := s.ingress.domainIssuer.certificate(ctx, d.Host)
	if err != nil || !domainCertificateCurrent(cert, now) || cert.Leaf.VerifyHostname(d.Host) != nil {
		d.State, d.ErrorStage, d.Reason, d.RenewalStatus = "error", "issuance", "CERTIFICATE_ISSUANCE_FAILED", "error"
		if errors.Is(err, errDomainCertificateVerification) {
			d.ErrorStage, d.Reason = "verification", "CERTIFICATE_NAME_CONSTRAINT"
		} else if err == nil {
			d.ErrorStage, d.Reason = "proxy_load", "CERTIFICATE_INVALID"
		}
		if previous != nil {
			d.State = "active"
		}
		s.setDomainState(ctx, d)
		return
	}
	d.State, d.ErrorStage, d.Reason, d.RenewalStatus = "active", "", "", "scheduled"
	if previous != nil && previous.Leaf.NotAfter.Before(cert.Leaf.NotAfter) {
		d.RenewalStatus = "renewed"
	}
	d.ExpiresAt = cert.Leaf.NotAfter.UnixMilli()
	s.ingress.certificates.Store(d.Host, liveDomainCertificate{d.ID, cert})
	if !s.setDomainState(ctx, d) {
		s.ingress.certificates.CompareAndDelete(d.Host, liveDomainCertificate{d.ID, cert})
	}
}

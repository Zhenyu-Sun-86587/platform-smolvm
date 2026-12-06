package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type organizationDomain struct {
	Host     string `json:"host"`
	Org      string `json:"organization_id"`
	Claim    string `json:"claim_id"`
	Verified bool   `json:"verified"`
}

func readOrganizationDomain(r row) (organizationDomain, error) {
	var d organizationDomain
	err := r.Scan(&d.Host, &d.Org, &d.Claim, &d.Verified)
	return d, err
}

func hostOverlap(a, b string) bool {
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

func (s *Server) organizationDomainView(d organizationDomain) map[string]any {
	state := "pending_dns"
	if d.Verified {
		state = "active"
	}
	return map[string]any{"host": d.Host, "state": state, "dns_records": []domainDNSRecord{
		{Name: "*." + d.Host, Type: "CNAME", Value: s.Config.Gateway.AppsDomain + "."},
		{Name: "_sandbox-org." + d.Host, Type: "TXT", Value: d.Claim},
	}}
}

func (s *Server) organizationDomainRoutes() {
	const collection = "/v1/organization/domains"
	admin := func(pattern string, run handler) {
		s.route(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			if err := p.AuthorizeOrganizationAdmin(); err != nil {
				return err
			}
			return run(w, r, p)
		})
	}
	admin("GET "+collection, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT host,organization_id,claim_id,verified
			FROM organization_domains WHERE organization_id=? ORDER BY host`, p.OrganizationID)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []map[string]any{}
		for rows.Next() {
			domain, err := readOrganizationDomain(rows)
			if err != nil {
				return err
			}
			items = append(items, s.organizationDomainView(domain))
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items})
	})
	admin("PUT "+collection+"/{host}", s.mutateOrganizationDomain)
	admin("DELETE "+collection+"/{host}", s.mutateOrganizationDomain)
}

func (s *Server) mutateOrganizationDomain(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if s.ingress.domainIssuer == nil {
		return &lifecycle.Failure{Code: "CUSTOM_DOMAIN_NOT_CONFIGURED", Message: "configure custom domain TLS first"}
	}
	host, err := s.domainName(strings.TrimPrefix(r.PathValue("host"), "*."))
	if err != nil {
		return err
	}
	management, _ := url.Parse(s.Config.API.PublicOrigin)
	if hostOverlap(host, s.Config.Gateway.AppsDomain) || hostOverlap(host, management.Hostname()) || len(host) > 225 {
		return registry.ErrInvalid
	}
	raw, err := s.applyAccessMutation(r, p, nil, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		domain, err := readOrganizationDomain(tx.QueryRowContext(ctx, `SELECT host,organization_id,claim_id,verified
			FROM organization_domains WHERE host=?`, host))
		if err == nil {
			if domain.Org != p.OrganizationID {
				return registry.MutationResult{}, registry.ErrConflict
			}
			if r.Method == http.MethodDelete {
				_, err := tx.ExecContext(ctx, "DELETE FROM organization_domains WHERE host=? AND organization_id=?", host, p.OrganizationID)
				return registry.MutationResult{}, err
			}
			return registry.MutationResult{Response: lifecycle.JSON(s.organizationDomainView(domain))}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return registry.MutationResult{}, err
		}
		if r.Method == http.MethodDelete {
			return registry.MutationResult{}, registry.ErrNotFound
		}
		var conflict bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM (SELECT host FROM organization_domains UNION ALL SELECT host FROM machine_domains) d
			WHERE d.host=?1 OR d.host LIKE '%.'||?1 OR ?1 LIKE '%.'||d.host
		)`, host).Scan(&conflict)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if conflict {
			return registry.MutationResult{}, registry.ErrConflict
		}
		claim, err := registry.NewID("sandbox-organization-")
		if err != nil {
			return registry.MutationResult{}, err
		}
		domain = organizationDomain{Host: host, Org: p.OrganizationID, Claim: claim}
		_, err = tx.ExecContext(ctx, "INSERT INTO organization_domains(host,organization_id,claim_id) VALUES(?,?,?)", host, domain.Org, domain.Claim)
		return registry.MutationResult{Response: lifecycle.JSON(s.organizationDomainView(domain))}, err
	})
	if err != nil {
		return err
	}
	s.DB.Notify("events")
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return write(w, http.StatusOK, raw)
}

func (s *Server) checkOrganizationDomains(ctx context.Context, resolver domainResolver) bool {
	dns, ok := resolver.(interface {
		LookupTXT(context.Context, string) ([]string, error)
	})
	if !ok {
		return false
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT host,organization_id,claim_id,verified FROM organization_domains")
	if err != nil {
		return true
	}
	var domains []organizationDomain
	for rows.Next() {
		domain, err := readOrganizationDomain(rows)
		if err != nil {
			rows.Close()
			return true
		}
		domains = append(domains, domain)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true
	}
	for _, domain := range domains {
		probe, cancel := context.WithTimeout(ctx, 4*time.Second)
		keys, err := dns.LookupTXT(probe, "_sandbox-org."+domain.Host+".")
		verified := err == nil && containsDNSProof(keys, domain.Claim) && s.organizationCNAME(probe, resolver, "verify-"+strings.TrimPrefix(domain.Claim, "sandbox-organization-")+"."+domain.Host)
		cancel()
		_, _ = s.DB.DB().ExecContext(ctx, "UPDATE organization_domains SET verified=? WHERE host=? AND claim_id=? AND verified<>?",
			verified, domain.Host, domain.Claim, verified)
	}
	return len(domains) > 0
}

func containsDNSProof(records []string, wanted string) bool {
	for _, record := range records {
		if record == wanted {
			return true
		}
	}
	return false
}

func (s *Server) organizationCNAME(ctx context.Context, resolver domainResolver, host string) bool {
	addr, err := resolver.LookupCNAME(ctx, host+".")
	return err == nil && strings.EqualFold(addr, s.Config.Gateway.AppsDomain+".")
}

type organizationWebTarget struct {
	Domain  organizationDomain
	Machine string
	Proxy   service
}

func (r organizationWebTarget) certificateTarget(host string) service {
	return service{ID: r.Domain.Claim + "/" + r.Machine + "/" + r.Proxy.ID, PublicHost: host}
}

func (s *Server) organizationWebHost(ctx context.Context, host string) (organizationWebTarget, bool) {
	var route organizationWebTarget
	if s.ingress.domainIssuer == nil || !config.DNSHostname(host) {
		return route, false
	}
	machineLabel, parent, ok := strings.Cut(host, ".")
	if !ok {
		return route, false
	}
	domain := func(host string) (organizationDomain, error) {
		return readOrganizationDomain(s.DB.ReadDB().QueryRowContext(ctx,
			"SELECT host,organization_id,claim_id,verified FROM organization_domains WHERE host=? AND verified=1", host))
	}
	route.Domain, _ = domain(parent)
	var serviceLabel string
	if route.Domain.Host == "" {
		serviceLabel = machineLabel
		machineLabel, parent, ok = strings.Cut(parent, ".")
		if !ok {
			return route, false
		}
		route.Domain, _ = domain(parent)
		if route.Domain.Host == "" {
			return route, false
		}
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT m.id,m.name FROM machines m
		JOIN machine_ownership o ON o.machine_id=m.id WHERE o.organization_id=? AND m.deleted_at IS NULL
		AND m.current_binding_id IS NOT NULL`, route.Domain.Org)
	if err != nil {
		return route, false
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return route, false
		}
		if lifecycle.SanitizeGuestHostname(name) == machineLabel {
			if route.Machine != "" {
				rows.Close()
				return route, false
			}
			route.Machine = id
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || route.Machine == "" {
		return route, false
	}
	if serviceLabel != "" {
		route.Proxy, err = readService(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+serviceCols+` FROM services
			WHERE machine_id=? AND enabled=1 AND kind IN ('http','https') AND substr(public_host,1,instr(public_host,'.')-1)=?`,
			route.Machine, serviceLabel))
		if err != nil {
			return route, false
		}
		route.Proxy.PublicHost = host
	}
	return route, true
}

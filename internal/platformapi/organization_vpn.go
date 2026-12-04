package platformapi

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type organizationVPN struct {
	Organization  string `json:"organization_id,omitempty"`
	Provider      string `json:"provider"`
	Interface     string `json:"interface"`
	Address       string `json:"address"`
	ManagementURL string `json:"management_url,omitempty"`
	ID            string `json:"-"`
}

type vpnContextKey struct{}

const vpnColumns = "organization_id,provider,interface,address,management_url,config_id"

func readOrganizationVPN(src row) (organizationVPN, error) {
	var v organizationVPN
	err := src.Scan(&v.Organization, &v.Provider, &v.Interface, &v.Address, &v.ManagementURL, &v.ID)
	return v, err
}

func (s *Server) vpnForMachine(ctx context.Context, machine string) (organizationVPN, error) {
	vpn, err := readOrganizationVPN(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+vpnColumns+`
		FROM organization_vpn WHERE organization_id=(SELECT organization_id FROM machine_ownership WHERE machine_id=?)`, machine))
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return vpn, err
}

func (s *Server) checkMachineVPN(ctx context.Context, machine string, entrance organizationVPN) error {
	vpn, err := s.vpnForMachine(ctx, machine)
	if err != nil {
		return err
	}
	if vpn != entrance {
		return registry.ErrNotFound
	}
	return nil
}

var vpnInterfacePattern = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$")
var vpnIPv4 = netip.MustParsePrefix("100.64.0.0/10")
var vpnIPv6 = netip.MustParsePrefix("fc00::/7")

func (v organizationVPN) attached() bool {
	iface, err := net.InterfaceByName(v.Interface)
	if err != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || !vpnTunnelDevice(v.Interface) {
		return false
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err == nil && prefix.Addr().String() == v.Address {
			return true
		}
	}
	return false
}

func (v *organizationVPN) validate() error {
	addr, err := netip.ParseAddr(v.Address)
	if err != nil || !(vpnIPv4.Contains(addr) || vpnIPv6.Contains(addr)) || !vpnInterfacePattern.MatchString(v.Interface) {
		return registry.ErrInvalid
	}
	v.Address = addr.String()
	switch v.Provider {
	case "tailscale":
		if v.ManagementURL != "" {
			return registry.ErrInvalid
		}
	case "netbird":
		if v.ManagementURL != "" {
			u, err := url.Parse(v.ManagementURL)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
				return registry.ErrInvalid
			}
		}
	default:
		return registry.ErrInvalid
	}
	return nil
}

func (s *Server) organizationVPNRoutes() {
	const path = "/v1/organization/vpn"
	admin := func(pattern string, run handler) {
		s.route(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			if err := p.AuthorizeOrganizationAdmin(); err != nil {
				return err
			}
			return run(w, r, p)
		})
	}
	admin("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		vpn, err := readOrganizationVPN(s.DB.ReadDB().QueryRowContext(r.Context(), "SELECT "+vpnColumns+" FROM organization_vpn WHERE organization_id=?", p.OrganizationID))
		if errors.Is(err, sql.ErrNoRows) {
			return write(w, http.StatusOK, map[string]string{"state": "disabled"})
		}
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, s.organizationVPNView(r.Context(), vpn))
	})
	admin("PUT "+path, s.setOrganizationVPN)
	admin("DELETE "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		_, err := s.applyAccessMutation(r, p, nil, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
				return registry.MutationResult{}, err
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM organization_vpn WHERE organization_id=?", p.OrganizationID)
			return registry.MutationResult{}, err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) setOrganizationVPN(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input organizationVPN
	if err := decode(r, &input); err != nil || input.Organization != "" || input.validate() != nil {
		return registry.ErrInvalid
	}
	if !p.InstallationOwner && !vpnEnrollmentMatches(p.OrganizationID, input) {
		return auth.ErrForbidden
	}
	if s.Config.API.TLSCert == "" {
		return &lifecycle.Failure{Code: "VPN_TLS_REQUIRED", Message: "Configure platform TLS before enabling private ingress."}
	}
	if !input.attached() {
		return &lifecycle.Failure{Code: "VPN_INTERFACE_UNAVAILABLE", Message: "Join the organization's VPN on this gateway and supply its interface and address."}
	}
	_, err := s.applyAccessMutation(r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		var conflict bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM organization_vpn WHERE organization_id<>? AND (interface=? OR address=?))",
			p.OrganizationID, input.Interface, input.Address).Scan(&conflict); err != nil {
			return registry.MutationResult{}, err
		}
		if conflict {
			return registry.MutationResult{}, registry.ErrConflict
		}
		id, err := registry.NewID("vpn_")
		if err != nil {
			return registry.MutationResult{}, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO organization_vpn(organization_id,provider,interface,address,management_url,config_id)
			VALUES(?,?,?,?,?,?) ON CONFLICT(organization_id) DO UPDATE SET provider=excluded.provider,interface=excluded.interface,
			address=excluded.address,management_url=excluded.management_url,config_id=excluded.config_id`,
			p.OrganizationID, input.Provider, input.Interface, input.Address, input.ManagementURL, id)
		return registry.MutationResult{}, err
	})
	if err != nil {
		return err
	}
	vpn, err := readOrganizationVPN(s.DB.ReadDB().QueryRowContext(r.Context(), "SELECT "+vpnColumns+" FROM organization_vpn WHERE organization_id=?", p.OrganizationID))
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, s.organizationVPNView(r.Context(), vpn))
}

// The local gateway operator may assign an enrolled device to a specific
// organization. Comparing the complete identity also prevents changing the
// advertised controller or reusing the interface for a different provider.
func vpnEnrollmentMatches(org string, input organizationVPN) bool {
	if org == "" {
		return false
	}
	path := os.Getenv("SANDBOX_ORGANIZATION_VPN_ENROLLMENTS")
	if path == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		return false
	}
	var approved []organizationVPN
	if err := json.Unmarshal(raw, &approved); err != nil {
		return false
	}
	input.Organization = org
	return slices.Contains(approved, input)
}

type vpnListenerFailure struct {
	config organizationVPN
	reason string
}

func (s *Server) organizationVPNView(ctx context.Context, v organizationVPN) map[string]any {
	state := "pending_listener"
	if active, ok := s.ingress.vpnListeners.Load(v.Organization); ok && active.(organizationVPN) == v {
		state = "active"
	}
	kind := "A"
	if addr, _ := netip.ParseAddr(v.Address); addr.Is6() {
		kind = "AAAA"
	}
	records := []domainDNSRecord{}
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT m.id FROM machines m JOIN machine_ownership o ON o.machine_id=m.id
		WHERE o.organization_id=? AND m.deleted_at IS NULL`, v.Organization)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				if host := machineWebHost(id, s.Config.Gateway.AppsDomain); host != "" {
					records = append(records, domainDNSRecord{Name: host, Type: kind, Value: v.Address})
				}
			}
		}
	}
	hosts, err := s.DB.ReadDB().QueryContext(ctx, `WITH live AS (
		SELECT m.id FROM machines m JOIN machine_ownership o ON o.machine_id=m.id
		WHERE o.organization_id=?1 AND m.deleted_at IS NULL
	)
	SELECT public_host FROM services WHERE machine_id IN live AND enabled=1 AND kind IN ('http','https') AND public_host IS NOT NULL
	UNION SELECT host FROM machine_domains WHERE machine_id IN live AND state='active'
	UNION SELECT '*.'||host FROM organization_domains WHERE organization_id=?1 AND verified=1
	ORDER BY 1`, v.Organization)
	if err == nil {
		defer hosts.Close()
		for hosts.Next() {
			var host string
			if hosts.Scan(&host) == nil {
				records = append(records, domainDNSRecord{Name: host, Type: kind, Value: v.Address})
			}
		}
	}
	out := map[string]any{"state": state, "vpn": v, "dns_records": records}
	if failure, ok := s.ingress.vpnFailures.Load(v.Organization); ok && failure.(vpnListenerFailure).config == v {
		out["state"], out["reason"] = "listener_error", failure.(vpnListenerFailure).reason
	}
	return out
}

func (s *Server) reconcileOrganizationVPN(ctx context.Context) {
	type endpoint struct {
		config organizationVPN
		server *http.Server
	}
	active := map[string]endpoint{}
	closeEndpoint := func(id string) {
		_ = active[id].server.Close()
		delete(active, id)
		s.ingress.vpnListeners.Delete(id)
	}
	defer func() {
		for id := range active {
			closeEndpoint(id)
		}
	}()
	_, port, err := net.SplitHostPort(s.Config.API.Listen)
	if err != nil || s.Config.API.TLSCert == "" {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		desired, err := s.organizationVPNs(ctx)
		if err == nil {
			for id, endpoint := range active {
				if desired[id] != endpoint.config || !endpoint.config.attached() {
					closeEndpoint(id)
				}
			}
			for id, vpn := range desired {
				if _, exists := active[id]; exists {
					continue
				}
				if !vpn.attached() {
					s.ingress.vpnFailures.Store(id, vpnListenerFailure{vpn, "VPN interface is down or has a different address"})
					continue
				}
				listener, err := vpn.listenTCP(ctx, port)
				if err != nil {
					s.ingress.vpnFailures.Store(id, vpnListenerFailure{vpn, err.Error()})
					continue
				}
				s.ingress.vpnFailures.Delete(id)
				server := &http.Server{
					Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10,
					TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
					ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
						return context.WithValue(ctx, vpnContextKey{}, vpn)
					},
				}
				if s.ingress.tlsConfig != nil {
					server.TLSConfig = s.ingress.tlsConfig.Clone()
				}
				active[id] = endpoint{config: vpn, server: server}
				s.ingress.vpnListeners.Store(id, vpn)
				go func() {
					err := server.ServeTLS(listener, s.Config.API.TLSCert, s.Config.API.TLSKey)
					if err != nil && !errors.Is(err, http.ErrServerClosed) {
						s.ingress.vpnFailures.Store(id, vpnListenerFailure{vpn, err.Error()})
					}
					s.ingress.vpnListeners.CompareAndDelete(id, vpn)
				}()
			}
		}
		for id := range active {
			if _, serving := s.ingress.vpnListeners.Load(id); !serving {
				closeEndpoint(id)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) organizationVPNs(ctx context.Context) (map[string]organizationVPN, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+vpnColumns+" FROM organization_vpn")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]organizationVPN)
	for rows.Next() {
		vpn, err := readOrganizationVPN(rows)
		if err != nil {
			return nil, err
		}
		out[vpn.Organization] = vpn
	}
	return out, rows.Err()
}

func (v organizationVPN) socketConfig() net.ListenConfig {
	return net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		return bindVPNDevice(raw, v.Interface)
	}}
}

func (v organizationVPN) listenTCP(ctx context.Context, port string) (net.Listener, error) {
	return ingressTCPListener(ctx, net.JoinHostPort(v.Address, port), v.Interface)
}

func (v organizationVPN) listenRaw(ctx context.Context, protocol string, port uint16) (rawSocket, error) {
	value := strconv.Itoa(int(port))
	if protocol == "tcp" {
		return v.listenTCP(ctx, value)
	}
	config := v.socketConfig()
	return config.ListenPacket(ctx, "udp", net.JoinHostPort(v.Address, value))
}

// ListenManagement permits a more specific VPN listener to share the HTTPS
// port with the management listener even when the latter binds all addresses.
func ListenManagement(ctx context.Context, address string) (net.Listener, error) {
	return ingressTCPListener(ctx, address, "")
}

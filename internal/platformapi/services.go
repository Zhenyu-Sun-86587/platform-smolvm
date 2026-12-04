package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sandbox-platform/internal/runtime/workerclient"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/servicehealth"
)

type service struct {
	Observation *servicehealth.Observation `json:"observation,omitempty"`
	Readiness   readiness                  `json:"readiness"`
	Auth        accessPolicy               `json:"auth"`
	SSHKey      string                     `json:"ssh_host_key,omitempty"`
	ID          string                     `json:"service_id"`
	MachineID   string                     `json:"machine_id"`
	Name        string                     `json:"name"`
	Revision    int64                      `json:"revision"`
	Protocol    string                     `json:"protocol"`
	GuestPort   uint16                     `json:"guest_port"`
	PublicHost  string                     `json:"public_host,omitempty"`
	PublicPort  int                        `json:"public_port,omitempty"`
	Enabled     bool                       `json:"enabled"`
	publicHTTPS bool
}

const serviceCols = "id,machine_id,name,revision,kind,guest_port,coalesce(public_host,''),coalesce(public_port,0),enabled,readiness_json,access_json"

type row interface{ Scan(...any) error }

func readService(r row) (service, error) {
	var v service
	var raw, access string
	err := r.Scan(&v.ID, &v.MachineID, &v.Name, &v.Revision, &v.Protocol, &v.GuestPort, &v.PublicHost, &v.PublicPort, &v.Enabled, &raw, &access)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &v.Readiness)
	}
	if err == nil {
		err = json.Unmarshal([]byte(access), &v.Auth)
	}
	return v, err
}
func (s *Server) serviceIdentity(ctx context.Context, v *service) error {
	if v.Protocol != "ssh" {
		return nil
	}
	m, err := s.DB.GetMachine(ctx, v.MachineID)
	if err != nil {
		return err
	}
	return s.serviceIdentityForMachine(ctx, v, m)
}

func (s *Server) serviceIdentityForMachine(ctx context.Context, v *service, m registry.Machine) error {
	if v.Protocol != "ssh" || m.CurrentBinding == nil || m.DeletedAt != nil {
		return nil
	}
	if m.CurrentBinding.RuntimeBundleID != "" {
		key, err := s.VerifiedNativeSSHKey(ctx, *m.CurrentBinding, v.GuestPort)
		v.SSHKey = key
		return err
	}
	var e struct {
		Ready bool   `json:"ssh_ready"`
		Key   string `json:"ssh_host_key"`
	}
	if err := json.Unmarshal(m.CurrentBinding.GuestManagementEvidence, &e); err != nil {
		return err
	}
	if e.Ready {
		v.SSHKey = e.Key
	}
	return nil
}
func (s *Server) getService(ctx context.Context, id string) (service, error) {
	v, err := readService(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+serviceCols+" FROM services WHERE id=?", id))
	if err == nil {
		err = s.serviceIdentity(ctx, &v)
	}
	return v, err
}

type serviceEdit struct {
	Readiness          *readiness    `json:"readiness,omitempty"`
	Auth               *accessPolicy `json:"auth,omitempty"`
	ID                 string        `json:"-"`
	Name               string        `json:"name"`
	GuestPort          uint16        `json:"guest_port"`
	Protocol           string        `json:"protocol"`
	ExpectedGeneration int64         `json:"expected_generation,omitempty"`
}
type ticket struct {
	Origin, Target, Secret, OrganizationID string
	Browser                                bool
	Expiry                                 time.Time
}

func (s *Server) serviceRoutes() {
	s.servicePatchRoute()
	s.Extra["service_create"] = s.editService
	s.Extra["service_delete"] = s.editService
	for _, kind := range []string{"service_create", "service_update", "service_delete"} {
		s.Recover[kind] = func(ctx context.Context, j *lifecycle.Job) error {
			if workerclient.ForAdapter(j.Runtime, j.Binding.RuntimeBundleID) == nil {
				return errors.New("dispatched operation needs specific outcome evidence")
			}
			j.Written = false
			return s.Extra[j.Op.Kind](ctx, j)
		}
	}
	s.route("POST /v1/machines/{machine}/services", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize("manage", mid); err != nil {
			return err
		}
		var v serviceEdit
		if err := decode(r, &v); err != nil {
			return err
		}
		if err := v.validate(); err != nil {
			return err
		}
		if len(v.Name) == 0 || len(v.Name) > 100 || v.GuestPort == 0 {
			return registry.ErrInvalid
		}
		switch v.Protocol {
		case "http", "https", "ssh", "tcp-mtls", "vnc":
		default:
			return registry.ErrInvalid
		}
		if v.Protocol == "tcp-mtls" && (s.Config.Gateway.ClientCA == "" || s.Config.API.TLSCert == "") {
			return &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "TCP listener requires configured mTLS client CA"}
		}
		return s.accept(w, r, p, v, registry.AcceptRequest{Kind: "service_create", MachineID: mid, ExpectedGeneration: v.ExpectedGeneration})
	})
	s.route("DELETE /v1/services/{svc}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		rev, err := revision(r)
		if err != nil {
			return err
		}
		var body struct{}
		if err = decode(r, &body); err != nil {
			return err
		}
		id := r.PathValue("svc")
		return s.acceptServiceChange(w, r, p, id, rev, "service_delete", map[string]any{"service_id": id, "revision": rev})
	})
	s.route("GET /v1/machines/{machine}/services", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize("read", mid); err != nil {
			return err
		}
		rows, err := s.DB.ReadDB().QueryContext(r.Context(), "SELECT "+serviceCols+" FROM services WHERE machine_id=? ORDER BY id", mid)
		if err != nil {
			return err
		}
		defer rows.Close()
		out := []service{}
		for rows.Next() {
			v, e := readService(rows)
			if e != nil {
				return e
			}
			out = append(out, v)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if len(out) > 0 {
			m, err := s.DB.GetMachine(r.Context(), mid)
			if err != nil {
				return err
			}
			for i := range out {
				if err := s.serviceIdentityForMachine(r.Context(), &out[i], m); err != nil {
					return err
				}
				s.projectServiceObservation(&out[i], m)
			}
		}
		return list(w, r, out, func(v service) string { return v.ID })
	})
	s.route("GET /v1/services/{svc}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		v, err := s.getService(r.Context(), r.PathValue("svc"))
		if err != nil {
			return err
		}
		if err = p.Authorize("read", v.MachineID); err != nil {
			return err
		}
		m, err := s.DB.GetMachine(r.Context(), v.MachineID)
		if err != nil {
			return err
		}
		s.projectServiceObservation(&v, m)
		return write(w, 200, v)
	})
	s.route("POST /v1/services/{svc}/tunnel-tickets", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		v, err := s.getService(r.Context(), r.PathValue("svc"))
		if err != nil {
			return err
		}
		if err = p.Authorize("tunnel", v.MachineID); err != nil {
			return err
		}
		desktop, err := s.requiresDesktopSession(r.Context(), v)
		if err != nil {
			return err
		}
		if desktop {
			return &lifecycle.Failure{Code: "DESKTOP_SESSION_REQUIRED", Message: "VNC tickets require a desktop session"}
		}
		return s.issueTicket(w, r, v.ID)
	})
	s.mux.HandleFunc("GET /v1/services/{svc}/tunnel", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.getService(r.Context(), r.PathValue("svc"))
		if err == nil {
			err = s.tunnel(w, r, v)
		}
		if err != nil {
			fail(w, r, err)
		}
	})
	s.mux.HandleFunc("GET /v1/machines/{machine}/ssh-tunnel", func(w http.ResponseWriter, r *http.Request) {
		mid := r.PathValue("machine")
		if managed, present := r.URL.Query()["managed"]; present {
			if len(managed) != 1 || managed[0] != "1" {
				fail(w, r, registry.ErrInvalid)
				return
			}
			if err := s.managedSSHTunnel(w, r, mid); err != nil {
				fail(w, r, err)
			}
			return
		}
		p, _, err := s.authenticate(r)
		if err == nil {
			err = p.Authorize("tunnel", mid)
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		v, err := readService(s.DB.ReadDB().QueryRowContext(r.Context(), "SELECT "+serviceCols+" FROM services WHERE machine_id=? AND kind='ssh' AND enabled=1 ORDER BY id LIMIT 1", mid))
		if err == nil {
			err = s.tunnel(w, r, v)
		}
		if err != nil {
			fail(w, r, err)
		}
	})
}
func (s *Server) issueTicket(w http.ResponseWriter, r *http.Request, target string) error {
	if r.Header.Get("Origin") != s.Config.API.PublicOrigin {
		return auth.ErrForbidden
	}
	p, secret, err := s.authenticate(r)
	if err != nil {
		return err
	}
	browser := secret != ""
	if !browser {
		secret = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	key, err := registry.NewID("ws_")
	if err != nil {
		return err
	}
	expiry := time.Now().Add(30 * time.Second)
	s.tickets.Store(key, ticket{s.Config.API.PublicOrigin, target, secret, p.OrganizationID, browser, expiry})
	time.AfterFunc(30*time.Second, func() { s.tickets.Delete(key) })
	return write(w, 200, map[string]any{"ticket": key, "expires_at": expiry.UTC()})
}
func (s *Server) streamPrincipal(r *http.Request, target string) (auth.Principal, error) {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.Config.API.PublicOrigin {
		return auth.Principal{}, auth.ErrForbidden
	}
	if r.Header.Get("Authorization") != "" {
		p, _, err := s.authenticate(r)
		return p, err
	}
	for _, proto := range strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		proto = strings.TrimSpace(proto)
		key, ok := strings.CutPrefix(proto, "ticket.")
		if !ok {
			continue
		}
		v, ok := s.tickets.LoadAndDelete(key)
		if !ok {
			return auth.Principal{}, auth.ErrUnauthenticated
		}
		t, ok := v.(ticket)
		if !ok {
			return auth.Principal{}, auth.ErrForbidden
		}
		if t.Target != target || t.Origin != r.Header.Get("Origin") || time.Now().After(t.Expiry) {
			return auth.Principal{}, auth.ErrForbidden
		}
		var p auth.Principal
		var err error
		if t.Browser {
			p, err = s.Auth.AuthenticateSession(r.Context(), t.Secret)
		} else {
			p, err = s.Auth.Authenticate(r.Context(), t.Secret)
		}
		if err != nil {
			return p, err
		}
		r = r.Clone(r.Context())
		r.Header.Set(OrganizationHeader, t.OrganizationID)
		return s.currentOrganization(r, p)
	}
	return auth.Principal{}, auth.ErrUnauthenticated
}
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request, v service) error {
	p, err := s.streamPrincipal(r, v.ID)
	if err != nil {
		return err
	}
	desktop, err := s.requiresDesktopSession(r.Context(), v)
	if err != nil {
		return err
	}
	if desktop {
		return &lifecycle.Failure{Code: "DESKTOP_SESSION_REQUIRED", Message: "VNC tunnels require a desktop session"}
	}
	return s.tunnelAuthorized(w, r, v, p, nil)
}

func (s *Server) tunnelAuthorized(w http.ResponseWriter, r *http.Request, v service, p auth.Principal, guard func(context.Context) error) error {
	if err := p.Authorize("tunnel", v.MachineID); err != nil {
		return err
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return registry.ErrInvalid
	}
	if guard != nil {
		if err := guard(r.Context()); err != nil {
			return err
		}
	}
	backend, check, release, err := s.resolve(r.Context(), p, v)
	if err != nil {
		return err
	}
	defer release()
	if guard != nil {
		checkBackend := check
		check = func(ctx context.Context) error {
			if err := guard(ctx); err != nil {
				return err
			}
			return checkBackend(ctx)
		}
	}
	protocol := "sandbox.tunnel.v1"
	if guard != nil {
		protocol = "sandbox.rfb.v1"
	}
	if v.Protocol == "ssh" {
		// The transparent tunnel does not observe the Guest sshd's authenticated
		// key or whether it identifies a unique device session.
		addBridgeSourceResponse(w.Header(), bridgeSource{})
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol}})
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	if err = backend.Tunnel(r.Context(), conn, check, guard == nil); err != nil {
		_ = conn.Close(websocket.StatusInternalError, "backend closed")
	}
	return nil
}
func (s *Server) resolve(ctx context.Context, p auth.Principal, v service) (gateway.Backend, func(context.Context) error, func(), error) {
	return s.resolveGuarded(ctx, p, v, nil)
}

func (s *Server) resolveGuarded(ctx context.Context, p auth.Principal, v service, guard func(context.Context) error) (gateway.Backend, func(context.Context) error, func(), error) {
	var empty gateway.Backend
	if !v.Enabled {
		return empty, nil, nil, registry.ErrConflict
	}
	if v.Protocol == "ssh" {
		sshRevision, err := s.sshIngressRevision(ctx, v.MachineID)
		if err != nil {
			return empty, nil, nil, err
		}
		previous := guard
		guard = func(ctx context.Context) error {
			if err := s.checkSSHIngress(ctx, v.MachineID, sshRevision); err != nil {
				return err
			}
			if previous != nil {
				return previous(ctx)
			}
			return nil
		}
	}
	reauthorize := func(ctx context.Context) error {
		if guard != nil {
			if err := guard(ctx); err != nil {
				return err
			}
		}
		current, err := s.getService(ctx, v.ID)
		if err != nil {
			return err
		}
		if !current.Enabled || current.Revision != v.Revision {
			return registry.ErrRevision
		}
		return nil
	}
	admission := ctx
	if v.Protocol == "ssh" {
		var cancel context.CancelFunc
		admission, cancel = context.WithTimeout(ctx, time.Duration(s.Config.Gateway.WaitSeconds)*time.Second)
		defer cancel()
	}
	initial, err := s.DB.GetMachine(admission, v.MachineID)
	if err != nil {
		return empty, nil, nil, err
	}
	before := serviceObservationIdentity(v, initial.CurrentBinding)
	stage := servicehealth.StageGuestManagement
	switch servicePower(initial.CurrentBinding) {
	case registry.PowerStandby, registry.PowerHibernated, registry.PowerStopped:
		stage = servicehealth.StageWake
	}
	var wakeWait time.Duration
	b, end, err := s.AccessAt(admission, p, v.MachineID, lifecycle.AccessEndpoint{WakeWait: &wakeWait,
		Trigger: "service_access", Revision: v.Revision, ServiceID: v.ID, Reauthorize: reauthorize, PublicIngress: v.publicHTTPS,
	})
	if err != nil {
		obs := servicehealth.Diagnose(stage, err)
		s.serviceHealth.Record(v.ID, before, obs)
		return empty, nil, nil, servicehealth.Annotate(err, obs)
	}
	key := serviceObservationIdentity(v, &b)
	observe := func(obs servicehealth.Observation) {
		s.serviceHealth.Record(v.ID, key, obs)
	}
	fail := func(err error, obs servicehealth.Observation) (gateway.Backend, func(context.Context) error, func(), error) {
		observe(obs)
		end()
		return empty, nil, nil, servicehealth.Annotate(err, obs)
	}
	if stage == servicehealth.StageWake {
		observe(servicehealth.Diagnose(stage, nil))
	}
	adapter, err := s.ForBinding(b)
	if err != nil {
		return fail(err, servicehealth.Diagnose(servicehealth.StageGuestManagement, err))
	}
	if v.Protocol == "ssh" {
		if v.SSHKey, err = s.awaitSSHKey(admission, p, b, v, reauthorize); err != nil {
			return fail(err, servicehealth.Diagnose(servicehealth.StageGuestManagement, err))
		}
		observe(servicehealth.Diagnose(servicehealth.StageGuestManagement, nil))
	}
	checkBinding := func(ctx context.Context) error {
		if guard != nil {
			if err := guard(ctx); err != nil {
				return err
			}
		}
		if p.CredentialID != "" {
			var active bool
			err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials c
				JOIN principals p ON p.id=c.principal_id WHERE c.id=? AND p.id=? AND p.disabled=0
				AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?))`,
				p.CredentialID, p.ID, time.Now().UnixMilli()).Scan(&active)
			if err != nil {
				return err
			}
			if !active {
				return auth.ErrUnauthenticated
			}
		}
		m, err := s.DB.GetMachine(ctx, v.MachineID)
		if err != nil {
			return err
		}
		if m.DeletedAt != nil || m.CurrentBinding == nil || m.CurrentBinding.ID != b.ID || m.CurrentBinding.Generation != b.Generation ||
			m.CurrentBinding.ExecutionRef() != b.ExecutionRef() {
			return registry.ErrGeneration
		}
		now, err := s.getService(ctx, v.ID)
		if err != nil {
			return err
		}
		if !now.Enabled || v.Revision != now.Revision {
			return registry.ErrRevision
		}
		if b.RuntimeBundleID != "" && v.Protocol == "ssh" && now.SSHKey != v.SSHKey {
			return registry.ErrGeneration
		}
		return nil
	}
	var backend gateway.Backend
	check := checkBinding
	if worker := workerclient.ForAdapter(adapter, b.RuntimeBundleID); worker != nil {
		backend, err = workerServiceBackend(ctx, worker, b, v)
		if err != nil {
			return fail(err, servicehealth.Unavailable(servicehealth.StageWorkerUpstream, "ATTACHMENT_UNAVAILABLE"))
		}
	} else {
		o, err := adapter.Observe(ctx, b.RuntimeName)
		if err != nil {
			return fail(err, servicehealth.Diagnose(servicehealth.StageGuestManagement, err))
		}
		var port uint16
		err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT host_port FROM port_allocations WHERE service_id=? AND binding_id=? AND state='bound'", v.ID, b.ID).Scan(&port)
		if err != nil {
			return fail(err, servicehealth.Unavailable(servicehealth.StageConfiguration, "PORT_PUBLICATION_UNAVAILABLE"))
		}
		backend = gateway.Backend{Port: port, Protocol: v.Protocol, ServerName: v.PublicHost}
		check = func(ctx context.Context) error {
			if err := checkBinding(ctx); err != nil {
				return err
			}
			fresh, err := adapter.Observe(ctx, b.RuntimeName)
			if err != nil {
				return err
			}
			if fresh.Labels["platform.binding"] != b.ID || fresh.State != "running" || !fresh.Identity.Equal(o.Identity) {
				return registry.ErrGeneration
			}
			for _, a := range fresh.Ports {
				if a.Guest == v.GuestPort && a.Host == port && a.Protocol == "tcp" {
					return nil
				}
			}
			return &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "runtime port publication changed"}
		}
	}
	if v.Readiness.Type == "http" {
		if err := check(ctx); err != nil {
			return fail(err, servicehealth.Diagnose(servicehealth.StageConfiguration, err))
		}
		err := probeHTTP(ctx, backend, v.Readiness)
		probe := servicehealth.Probe(err)
		if err != nil {
			return fail(err, probe)
		}
		observe(probe)
	}
	backend.WakeWait = wakeWait
	backend.Observe = func(err error) string {
		obs := servicehealth.Diagnose(servicehealth.StageWorkerUpstream, err)
		observe(obs)
		return obs.ReasonCode
	}
	return backend, check, end, nil
}

// Keep the Wake hold while the System SSH job verifies the new execution's
// host key, before the gateway opens a Guest stream.
func (s *Server) awaitSSHKey(ctx context.Context, p auth.Principal, b registry.Binding, v service, reauthorize func(context.Context) error) (string, error) {
	notReady := &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "binding SSH identity not yet verified"}
	if b.RuntimeBundleID == "" {
		if err := s.serviceIdentity(ctx, &v); err == nil && v.SSHKey != "" {
			return v.SSHKey, nil
		}
		return "", notReady
	}
	if v.GuestPort != lifecycle.SystemSSHPort {
		return "", notReady
	}
	return s.awaitNativeSSHKey(ctx, p, b, reauthorize)
}

func (s *Server) awaitNativeSSHKey(ctx context.Context, p auth.Principal, b registry.Binding, reauthorize func(context.Context) error) (string, error) {
	var key string
	err := s.DB.Until(ctx, b.MachineID, func() (bool, error) {
		if err := s.CheckAccessPrincipal(ctx, p, b.MachineID); err != nil {
			return false, err
		}
		if err := reauthorize(ctx); err != nil {
			return false, err
		}
		m, err := s.DB.GetMachine(ctx, b.MachineID)
		if err != nil {
			return false, err
		}
		if m.DeletedAt != nil || m.CurrentBinding == nil || m.CurrentBinding.ID != b.ID || m.CurrentBinding.ExecutionRef() != b.ExecutionRef() {
			return false, registry.ErrGeneration
		}
		if !lifecycle.GuestHostnameApplied(*m.CurrentBinding, m.Name) {
			return false, nil
		}
		key, err = s.VerifiedNativeSSHKey(ctx, *m.CurrentBinding, lifecycle.SystemSSHPort)
		if err == nil && key == "" && m.ActiveOperationID == "" {
			err = s.RequestNativeSSH(ctx, *m.CurrentBinding)
			if errors.Is(err, registry.ErrOperationActive) {
				err = nil
			}
		}
		return key != "", err
	})
	if ctx.Err() != nil {
		return "", &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "binding SSH identity not yet verified"}
	}
	if err != nil {
		return "", err
	}
	return key, s.RequireGuestTools(ctx, b)
}

func (s *Server) serviceHTTP(w http.ResponseWriter, r *http.Request, host string) {
	mid := s.webMachine(host)
	organization, viaOrganization := s.organizationWebHost(r.Context(), host)
	if viaOrganization {
		mid = organization.Machine
	}
	defaultEntrance := mid != "" && organization.Proxy.ID == ""
	domain, custom := s.activeDomain(r.Context(), host)
	if custom {
		mid = domain.MachineID
	}
	var v service
	var settings ingressSettings
	var err error
	proxy, proxyParent, customProxy := s.customProxyForHost(r.Context(), host)
	if customProxy {
		v = proxy
	} else if viaOrganization && organization.Proxy.ID != "" {
		v = organization.Proxy
	} else if mid == "" {
		v, err = s.httpServiceForHost(r.Context(), host)
	} else {
		v, settings, err = s.defaultHTTPSTarget(r.Context(), mid)
	}
	v.publicHTTPS = defaultEntrance && settings.HTTPSPublic && r.URL.Path != "/.sandbox/session"
	machine := v.MachineID
	if machine == "" {
		machine = mid
	}
	entrance, _ := r.Context().Value(vpnContextKey{}).(organizationVPN)
	if machine == "" || errors.Is(err, registry.ErrNotFound) || errors.Is(err, sql.ErrNoRows) ||
		s.checkMachineVPN(r.Context(), machine, entrance) != nil {
		w.Header().Set(gateway.ForwardingHeader, "not_started")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		w.Header().Set(gateway.ForwardingHeader, "not_started")
		if !v.publicHTTPS && s.machineWebNavigation(w, r, host) {
			return
		}
		// Resolve ambiguity for an authorized caller without disclosing inventory
		// or starting a Guest for anonymous visitors.
		if mid != "" {
			if p, _, authErr := s.authenticate(r); authErr == nil && p.Authorize("tunnel", mid) == nil {
				fail(w, r, err)
				return
			}
		}
		fail(w, r, auth.ErrUnauthenticated)
		return
	}
	var p auth.Principal
	if !v.publicHTTPS {
		var handled bool
		p, handled, err = s.previewAuth(w, r, v)
		if errors.Is(err, auth.ErrUnauthenticated) && s.machineWebNavigation(w, r, host) {
			return
		}
		if handled {
			return
		}
		if err == nil {
			err = p.Authorize(auth.ActionTunnel, v.MachineID)
		}
		if err != nil {
			fail(w, r, err)
			return
		}
	}
	if defaultEntrance && s.botChallenge(w, r, mid, settings) {
		return
	}
	var guard func(context.Context) error
	if viaOrganization {
		guard = func(ctx context.Context) error {
			fresh, ok := s.organizationWebHost(ctx, host)
			if !ok || fresh.Domain.Claim != organization.Domain.Claim || fresh.Machine != organization.Machine ||
				fresh.Proxy.ID != organization.Proxy.ID || fresh.Proxy.Revision != organization.Proxy.Revision {
				return registry.ErrRevision
			}
			if fresh.Proxy.ID != "" {
				return nil
			}
			target, policy, err := s.defaultHTTPSTarget(ctx, mid)
			if err != nil {
				return err
			}
			if target.Revision != v.Revision || policy.Revision != settings.Revision {
				return registry.ErrRevision
			}
			return s.checkBotAdmission(r, ctx, mid, settings)
		}
	} else if customProxy {
		guard = func(ctx context.Context) error {
			current, parent, ok := s.customProxyForHost(ctx, host)
			if !ok || parent.ID != proxyParent.ID || parent.Revision != proxyParent.Revision || current.ID != v.ID || current.Revision != v.Revision {
				return registry.ErrRevision
			}
			return nil
		}
	} else if mid != "" {
		guard = func(ctx context.Context) error {
			if custom {
				current, ok := s.activeDomain(ctx, host)
				if !ok || current.ID != domain.ID {
					return registry.ErrRevision
				}
			}
			fresh, policy, err := s.defaultHTTPSTarget(ctx, mid)
			if err != nil {
				return err
			}
			if fresh.ID != v.ID || fresh.Revision != v.Revision || policy.Revision != settings.Revision {
				return registry.ErrRevision
			}
			if v.publicHTTPS && !policy.HTTPSPublic {
				return auth.ErrForbidden
			}
			if defaultEntrance {
				return s.checkBotAdmission(r, ctx, mid, settings)
			}
			return nil
		}
	}
	routeGuard := guard
	guard = func(ctx context.Context) error {
		if err := s.checkMachineVPN(ctx, machine, entrance); err != nil {
			return err
		}
		if routeGuard != nil {
			return routeGuard(ctx)
		}
		return nil
	}
	if s.serveBrowserPreviewWake(w, r, p, v, settings, guard) {
		return
	}
	var b gateway.Backend
	var check func(context.Context) error
	var end func()
	if mid != "" && v.Protocol == "" {
		b, check, end, err = s.resolveDefaultHTTPS(r.Context(), p, v, settings, guard)
	} else {
		b, check, end, err = s.resolveGuarded(r.Context(), p, v, guard)
	}
	if err != nil {
		w.Header().Set(gateway.ForwardingHeader, "not_started")
		fail(w, r, err)
		return
	}
	defer end()
	b.HTTP(w, r, check)
}

func (s *Server) requestedService(ctx context.Context, j *lifecycle.Job) (service, error) {
	var v serviceEdit
	if err := json.Unmarshal(j.Op.Request, &v); err != nil {
		return service{}, err
	}
	svc := service{ID: "svc-" + j.Op.ID[3:], MachineID: j.Op.MachineID, Name: v.Name, Revision: 1, Protocol: v.Protocol, GuestPort: v.GuestPort}
	if v.Protocol == "http" || v.Protocol == "https" {
		machine, err := s.DB.GetMachine(ctx, svc.MachineID)
		if err != nil {
			return service{}, err
		}
		svc.PublicHost = namedHTTPSHost(machine.Name, svc.Name, s.Config.Gateway.AppsDomain)
		if svc.PublicHost == "" {
			return service{}, &lifecycle.Failure{Code: "NAMED_HTTPS_ADDRESS_INVALID", Message: "configure an applications domain that fits the machine and service name"}
		}
	}
	if v.Readiness != nil {
		svc.Readiness = *v.Readiness
	}
	return svc, nil
}

func (s *Server) insertService(ctx context.Context, tx *sql.Tx, svc service, enabled bool) error {
	var domain any
	if svc.PublicHost != "" {
		domain = svc.PublicHost
	}
	var publicPort any
	if svc.Protocol == "tcp-mtls" {
		rng := s.Config.Gateway.TCPRange
		for n := rng[0]; n <= rng[1]; n++ {
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM services WHERE public_port=?", n).Scan(&count); err != nil {
				return err
			}
			if count == 0 {
				host, _, _ := net.SplitHostPort(s.Config.API.Listen)
				l, e := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(n)))
				if e == nil {
					l.Close()
					publicPort = n
					break
				}
			}
		}
		if publicPort == nil {
			return errors.New("no free mTLS port")
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO services(id,machine_id,name,revision,kind,guest_port,public_host,public_port,readiness_json,access_json,enabled)
		VALUES(?,?,?,1,?,?,?,?,?, '{"private":true}',?) ON CONFLICT(public_host) DO NOTHING`, svc.ID, svc.MachineID, svc.Name, svc.Protocol, svc.GuestPort, domain, publicPort, string(lifecycle.JSON(svc.Readiness)), enabled)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		if err != nil {
			return err
		}
		return &lifecycle.Failure{Code: "NAMED_HTTPS_ADDRESS_IN_USE", Message: "this machine and service name resolve to an existing HTTPS address"}
	}
	return nil
}

func (s *Server) editService(ctx context.Context, j *lifecycle.Job) error {
	if worker := workerclient.ForAdapter(j.Runtime, j.Binding.RuntimeBundleID); worker != nil {
		return s.editWorkerService(ctx, j, worker)
	}
	o, err := j.Runtime.Observe(ctx, j.Binding.RuntimeName)
	if err != nil {
		return err
	}
	if o.Labels["platform.binding"] != j.Binding.ID {
		return registry.ErrGeneration
	}
	var svc service
	var host uint16
	desired := append([]rt.Port{}, o.Ports...)
	if j.Op.Kind == "service_create" {
		svc, err = s.requestedService(ctx, j)
		if err != nil {
			return err
		}
		for _, port := range desired {
			if port.Guest == svc.GuestPort {
				return errors.New("guest port already published")
			}
		}
		host, err = registry.WriteResult(ctx, s.DB, func(tx *sql.Tx) (uint16, error) {
			if err := s.insertService(ctx, tx, svc, false); err != nil {
				return 0, err
			}
			host, err := j.AllocateServicePort(ctx, tx, "port_"+j.Op.ID, svc.ID, svc.GuestPort, s.Config.Gateway.BackendRange[0])
			if host == 0 && err == nil {
				err = errors.New("backend port range exhausted")
			}
			return host, err
		})
		if err != nil {
			return err
		}
		desired = append(desired, rt.Port{Guest: svc.GuestPort, Host: host, Protocol: "tcp"})
		j.Written = true
	} else {
		var v struct {
			ID       string `json:"service_id"`
			Revision int64  `json:"revision"`
		}
		if err = json.Unmarshal(j.Op.Request, &v); err != nil {
			return err
		}
		svc, err = s.getService(ctx, v.ID)
		if err != nil {
			return err
		}
		if svc.Revision != v.Revision || svc.MachineID != j.Op.MachineID {
			return registry.ErrRevision
		}
		err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT host_port FROM port_allocations WHERE service_id=? AND binding_id=? AND state='bound'", svc.ID, j.Binding.ID).Scan(&host)
		if err != nil {
			return err
		}
		desired = nil
		for _, a := range o.Ports {
			if a.Host != host || a.Guest != svc.GuestPort {
				desired = append(desired, a)
			}
		}
	}
	if err = j.Stage(ctx, "set_ports", ""); err != nil {
		return err
	}
	if _, err = j.Runtime.SetPorts(ctx, j.Binding.RuntimeName, desired); err != nil {
		return err
	}
	j.Written = true
	o, err = j.Runtime.Observe(ctx, j.Binding.RuntimeName)
	if err != nil {
		return err
	}
	found := false
	for _, a := range o.Ports {
		if a.Host == host && a.Guest == svc.GuestPort {
			found = true
		}
	}
	if found != (j.Op.Kind == "service_create") {
		return fmt.Errorf("port update did not match desired publication")
	}
	obs := lifecycle.Evidence(o)
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Observation: &obs, Result: lifecycle.JSON(map[string]string{"service_id": svc.ID}), Apply: func(ctx context.Context, tx *sql.Tx) error {
		if j.Op.Kind == "service_create" {
			if _, err := tx.ExecContext(ctx, "UPDATE services SET enabled=1 WHERE id=?", svc.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE port_allocations SET state='bound' WHERE service_id=? AND binding_id=?", svc.ID, j.Binding.ID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, "UPDATE port_allocations SET state='released',service_id=NULL WHERE service_id=?", svc.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM services WHERE id=?", svc.ID); err != nil {
				return err
			}
		}
		return registry.AppendEvent(ctx, tx, "service", j.Op.MachineID, j.Op.ID, map[string]string{"service_id": svc.ID}, false)
	}})
}

func serviceObservationIdentity(v service, b *registry.Binding) servicehealth.Identity {
	key := servicehealth.Identity{ServiceRevision: v.Revision}
	if b != nil {
		key.BindingID, key.BindingGeneration, key.IncarnationID, key.ExecutionEpoch = b.ID, b.Generation, b.IncarnationID, b.ExecutionEpoch
		if b.RuntimeBundleID == "" && b.RuntimeInstanceID == "" {
			key.IncarnationID = string(b.RuntimeIdentity)
		}
	}
	return key
}

func servicePower(b *registry.Binding) registry.PowerState {
	if b == nil {
		return registry.PowerUnknown
	}
	if b.RuntimeBundleID == "" && b.RuntimeInstanceID == "" {
		return officialPowerState(*b)
	}
	return b.PowerState
}

func (s *Server) projectServiceObservation(v *service, m registry.Machine) {
	running := m.DeletedAt == nil && servicePower(m.CurrentBinding) == registry.PowerRunning
	observation := s.serviceHealth.View(v.ID, serviceObservationIdentity(*v, m.CurrentBinding), v.Enabled, running)
	v.Observation = &observation
}

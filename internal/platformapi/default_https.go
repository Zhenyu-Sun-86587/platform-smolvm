package platformapi

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/runtime/workerclient"
)

var autoHTTPSPorts = [...]uint16{80, 443, 8080, 8000, 3000, 5000, 5173}

type defaultHTTPSObservation struct {
	Port      uint16    `json:"observed_port,omitempty"`
	Protocol  string    `json:"observed_protocol,omitempty"`
	LastProbe time.Time `json:"last_probe"`
	Error     string    `json:"probe_error,omitempty"`
}

type defaultHTTPSKey struct {
	Machine    string
	Binding    string
	Worker     string
	Epoch      int64
	Generation int64
	Revision   int64
}

func httpsKey(b registry.Binding, revision int64) defaultHTTPSKey {
	return defaultHTTPSKey{b.MachineID, b.ID, b.WorkerID, b.ExecutionEpoch, b.Generation, revision}
}

type defaultHTTPSRecorded struct {
	Key         defaultHTTPSKey
	Observation defaultHTTPSObservation
}

func (s *Server) defaultHTTPSTarget(ctx context.Context, mid string) (service, ingressSettings, error) {
	host := machineWebHost(mid, s.Config.Gateway.AppsDomain)
	if host == "" {
		return service{}, ingressSettings{}, registry.ErrNotFound
	}
	settings, err := readIngress(ctx, s.DB.ReadDB(), mid)
	if err != nil {
		return service{}, settings, err
	}
	if settings.Mode == "auto" {
		target, err := s.httpServiceForHost(ctx, host)
		if !errors.Is(err, sql.ErrNoRows) {
			return target, settings, err
		}
	}
	m, err := s.DB.GetMachine(ctx, mid)
	if err != nil {
		return service{}, settings, err
	}
	if m.DeletedAt != nil {
		return service{}, settings, registry.ErrNotFound
	}
	return service{ID: "default-https/" + mid, MachineID: mid, Enabled: true, PublicHost: host, Revision: settings.Revision}, settings, nil
}

func (s *Server) defaultHTTPSView(ctx context.Context, m registry.Machine, settings ingressSettings) (map[string]any, error) {
	v := map[string]any{"priority_ports": autoHTTPSPorts, "fallback_port": 8000, "upstream_readiness": "unavailable"}
	host := machineWebHost(m.ID, s.Config.Gateway.AppsDomain)
	if host == "" {
		return v, nil
	}
	v["url"] = "https://" + host
	v["upstream_readiness"] = "unobserved"
	if settings.Mode == "manual" {
		v["configured_port"] = settings.Port
	}
	if servicePower(m.CurrentBinding) != registry.PowerRunning {
		v["upstream_readiness"] = "not_running"
	}
	target, _, err := s.defaultHTTPSTarget(ctx, m.ID)
	if err != nil {
		var f *lifecycle.Failure
		if errors.As(err, &f) && f.Code == "AMBIGUOUS_WEB_SERVICE" {
			v["upstream_readiness"] = "ambiguous"
			return v, nil
		}
		return nil, err
	}
	if target.Protocol != "" {
		v["selected_service"] = target.ID
		v["configured_port"] = target.GuestPort
		s.projectServiceObservation(&target, m)
		v["service_observation"] = target.Observation
		if target.Observation.ObservedAt != nil && servicePower(m.CurrentBinding) == registry.PowerRunning {
			v["upstream_readiness"] = target.Observation.Status
		}
		return v, nil
	}
	if m.CurrentBinding != nil && servicePower(m.CurrentBinding) == registry.PowerRunning {
		if raw, ok := s.ingress.probes.Load(m.ID); ok {
			p := raw.(defaultHTTPSRecorded)
			if p.Key == httpsKey(*m.CurrentBinding, settings.Revision) {
				v["probe"] = p.Observation
				if p.Observation.Error == "" {
					v["upstream_readiness"] = "ready"
				} else {
					v["upstream_readiness"] = "not_ready"
				}
			}
		}
	}
	return v, nil
}

func (s *Server) defaultPreviewRoute() {
	s.route("POST /v1/machines/{machine}/ingress/preview-ticket", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionTunnel, mid); err != nil {
			return err
		}
		if r.Header.Get("Origin") != s.Config.API.PublicOrigin {
			return auth.ErrForbidden
		}
		host := machineWebHost(mid, s.Config.Gateway.AppsDomain)
		if custom := r.URL.Query().Get("domain"); custom != "" {
			d, ok := s.activeDomain(r.Context(), custom)
			if !ok || d.MachineID != mid {
				return registry.ErrNotFound
			}
			host = d.Host
		}
		target, _, err := s.defaultHTTPSTarget(r.Context(), mid)
		if err != nil {
			return err
		}
		return s.issuePreview(w, p, target.ID, host)
	})
}

func candidateProtocol(port uint16, protocol string) string {
	if protocol != "" {
		return protocol
	}
	if port == 443 {
		return "https"
	}
	return "http"
}

func checkHTTPProtocol(ctx context.Context, backend gateway.Backend, check func(context.Context) error, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, ServerName: backend.ServerName},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return backend.Dial(ctx, check)
		},
	}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, backend.URL()+"/", nil)
	if err != nil {
		return err
	}
	req.Host = host
	res, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, res.Body)
	return err
}

func (s *Server) resolveDefaultHTTPS(ctx context.Context, p auth.Principal, target service, settings ingressSettings, guard func(context.Context) error) (gateway.Backend, func(context.Context) error, func(), error) {
	var empty gateway.Backend
	var wakeWait time.Duration
	b, end, err := s.AccessAt(ctx, p, target.MachineID, lifecycle.AccessEndpoint{WakeWait: &wakeWait,
		Trigger: "service_access", Revision: settings.Revision, Reauthorize: guard, PublicIngress: target.publicHTTPS,
	})
	if err != nil {
		return empty, nil, nil, err
	}
	check := func(ctx context.Context) error {
		if !target.publicHTTPS {
			if err := s.CheckAccessPrincipal(ctx, p, target.MachineID); err != nil {
				return err
			}
		}
		if err := s.currentIngressBinding(ctx, b); err != nil {
			return err
		}
		return guard(ctx)
	}
	if err := check(ctx); err != nil {
		end()
		return empty, nil, nil, err
	}
	backendFor, err := s.defaultHTTPSBackendFactory(ctx, b, target.PublicHost)
	if err != nil {
		end()
		return empty, nil, nil, err
	}
	key := httpsKey(b, settings.Revision)
	record := func(o defaultHTTPSObservation) {
		s.ingress.probes.Store(target.MachineID, defaultHTTPSRecorded{key, o})
	}
	if raw, ok := s.ingress.probes.Load(target.MachineID); ok {
		p := raw.(defaultHTTPSRecorded)
		if p.Key == key && p.Observation.Error == "" && time.Since(p.Observation.LastProbe) < 15*time.Second {
			if backend, err := backendFor(p.Observation.Port, p.Observation.Protocol); err == nil {
				backend.Observe = func(err error) string {
					if err != nil {
						record(defaultHTTPSObservation{Port: p.Observation.Port, Protocol: p.Observation.Protocol, LastProbe: time.Now().UTC(), Error: "UPSTREAM_NO_HTTP_RESPONSE"})
					}
					return ""
				}
				backend.WakeWait = wakeWait
				return backend, check, end, nil
			}
		}
	}
	ports := autoHTTPSPorts[:]
	fallback := uint16(8000)
	if settings.Mode == "manual" {
		ports = []uint16{settings.Port}
		fallback = settings.Port
	}
	start := time.Now().UTC()
	for _, port := range ports {
		if err := ctx.Err(); err != nil {
			end()
			return empty, nil, nil, err
		}
		protocol := candidateProtocol(port, settings.Protocol)
		backend, err := backendFor(port, protocol)
		if err != nil || checkHTTPProtocol(ctx, backend, check, target.PublicHost) != nil {
			continue
		}
		record(defaultHTTPSObservation{Port: port, Protocol: protocol, LastProbe: start})
		backend.Observe = func(err error) string {
			if err != nil {
				record(defaultHTTPSObservation{Port: port, Protocol: protocol, LastProbe: time.Now().UTC(), Error: "UPSTREAM_NO_HTTP_RESPONSE"})
			}
			return ""
		}
		backend.WakeWait = wakeWait
		return backend, check, end, nil
	}
	record(defaultHTTPSObservation{Port: fallback, Protocol: candidateProtocol(fallback, settings.Protocol), LastProbe: start, Error: "UPSTREAM_NO_HTTP_RESPONSE"})
	end()
	return empty, nil, nil, &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: fmt.Sprintf("no HTTP upstream responded; candidate Guest port is %d", fallback)}
}

func (s *Server) defaultHTTPSBackendFactory(ctx context.Context, b registry.Binding, host string) (func(uint16, string) (gateway.Backend, error), error) {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return nil, err
	}
	if worker := workerclient.ForAdapter(adapter, b.RuntimeBundleID); worker != nil {
		attachment, err := workerServiceAttachment(ctx, worker, b)
		if err != nil {
			return nil, err
		}
		return func(port uint16, protocol string) (gateway.Backend, error) {
			return gateway.Backend{Port: port, Protocol: protocol, ServerName: host, DialPrivate: func(ctx context.Context) (net.Conn, error) {
				return worker.DialAttachment(ctx, attachment, port, "tcp")
			}}, nil
		}, nil
	}
	o, err := adapter.Observe(ctx, b.RuntimeName)
	if err != nil {
		return nil, err
	}
	if o.State != "running" || o.Labels["platform.binding"] != b.ID {
		return nil, registry.ErrGeneration
	}
	return func(port uint16, protocol string) (gateway.Backend, error) {
		for _, e := range o.Ports {
			if e.Protocol == "tcp" && e.Guest == port {
				published := e.Host
				return gateway.Backend{Port: published, Protocol: protocol, ServerName: host, DialPrivate: func(ctx context.Context) (net.Conn, error) {
					fresh, err := adapter.Observe(ctx, b.RuntimeName)
					if err != nil {
						return nil, err
					}
					if fresh.Labels["platform.binding"] == b.ID && fresh.State == "running" && fresh.Identity.Equal(o.Identity) {
						for _, candidate := range fresh.Ports {
							if candidate == e {
								var dialer net.Dialer
								return dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(published))))
							}
						}
					}
					return nil, registry.ErrGeneration
				}}, nil
			}
		}
		return gateway.Backend{}, registry.ErrNotFound
	}, nil
}

func (s *Server) currentIngressBinding(ctx context.Context, expected registry.Binding) error {
	m, err := s.DB.GetMachine(ctx, expected.MachineID)
	if err != nil {
		return err
	}
	current := m.CurrentBinding
	if m.DeletedAt != nil || current == nil || current.ID != expected.ID || current.Generation != expected.Generation ||
		current.BundleRoute() != expected.BundleRoute() || current.ExecutionRef() != expected.ExecutionRef() ||
		servicePower(current) != registry.PowerRunning {
		return registry.ErrGeneration
	}
	return s.DB.CheckWorkerEntrance(ctx, current.WorkerID, "access")
}

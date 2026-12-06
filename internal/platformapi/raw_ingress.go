package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/runtime/workerclient"
)

const rawTCP = 1
const rawUDP = 2

type rawMapping struct {
	ID, MachineID         string
	GuestPort, PublicPort uint16
	Protocols             int
	Revision              int64
}

const rawFields = "mapping_id,machine_id,guest_port,public_port,protocols,revision"

func readRawMapping(r row) (rawMapping, error) {
	var v rawMapping
	err := r.Scan(&v.ID, &v.MachineID, &v.GuestPort, &v.PublicPort, &v.Protocols, &v.Revision)
	return v, err
}

func rawProtocolFlags(values []string) (int, bool) {
	flags := 0
	for _, v := range values {
		switch v {
		case "tcp":
			flags |= rawTCP
		case "udp":
			flags |= rawUDP
		default:
			return 0, false
		}
	}
	if len(values) == 0 {
		flags = rawTCP
	}
	return flags, true
}

func rawProtocolNames(flags int) []string {
	out := []string{}
	if flags&rawTCP != 0 {
		out = append(out, "tcp")
	}
	if flags&rawUDP != 0 {
		out = append(out, "udp")
	}
	return out
}

type rawListenerKey struct{ ID, Protocol string }

type rawListener struct {
	vpn             organizationVPN
	mu              sync.Mutex
	stop            context.CancelFunc
	mapping         rawMapping
	failed          bool
	observedBinding registry.Binding
	upstream        string
}

func (s *Server) rawView(ctx context.Context, m rawMapping, machine registry.Machine, wakeSupport string) map[string]any {
	port := strconv.Itoa(int(m.PublicPort))
	infos := make(map[string]any)
	for _, protocol := range rawProtocolNames(m.Protocols) {
		listener, state := "allocated", "unobserved"
		reason := ""
		if s.Config.Gateway.RawPublicHost == "" {
			listener = "unavailable"
			reason = "RAW_LISTENER_NOT_CONFIGURED"
		}
		if value, ok := s.ingress.raw.Load(rawListenerKey{m.ID, protocol}); ok {
			r := value.(*rawListener)
			r.mu.Lock()
			if r.failed {
				listener = "error"
				reason = "PUBLIC_PORT_BIND_FAILED"
			} else {
				listener = "listening"
			}
			if b := machine.CurrentBinding; b != nil && servicePower(b) == registry.PowerRunning && r.mapping.Revision == m.Revision &&
				b.BundleRoute() == r.observedBinding.BundleRoute() && b.ID == r.observedBinding.ID && b.ExecutionRef() == r.observedBinding.ExecutionRef() && r.upstream != "" {
				state = r.upstream
				if state == "unreachable" {
					reason = "RAW_UPSTREAM_UNREACHABLE"
				}
			}
			r.mu.Unlock()
		}
		if servicePower(machine.CurrentBinding) != registry.PowerRunning {
			state = "not_running"
		}
		infos[protocol] = map[string]string{"listener": listener, "upstream": state, "last_error": reason}
	}
	var epoch, generation int64
	if machine.CurrentBinding != nil {
		epoch = machine.CurrentBinding.ExecutionEpoch
		generation = machine.CurrentBinding.Generation
	}
	host := s.rawEndpointHost(ctx, machine.ID)
	return map[string]any{"mapping_id": m.ID, "guest_port": m.GuestPort, "public_port": m.PublicPort,
		"revision": m.Revision, "protocols": rawProtocolNames(m.Protocols), "worker_id": machine.WorkerID,
		"execution_epoch": epoch, "binding_generation": generation, "state": infos, "wake_support": wakeSupport,
		"public_endpoint": net.JoinHostPort(host, port)}
}

func (s *Server) rawIngressViews(ctx context.Context, m registry.Machine) ([]map[string]any, error) {
	wakeSupport := "none"
	if m.CurrentBinding != nil {
		policy, err := s.DB.LifecyclePolicy(ctx, m.ID)
		if err != nil && !errors.Is(err, registry.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var status lifecycle.WorkerLifecycleStatus
		if json.Unmarshal(policy.Worker, &status) == nil && status.RawStandbyWake &&
			status.Execution() == lifecycle.WorkerExecution(*m.CurrentBinding) {
			wakeSupport = "standby"
		}
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+rawFields+" FROM machine_raw_ports WHERE machine_id=? ORDER BY guest_port", m.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		v, err := readRawMapping(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s.rawView(ctx, v, m, wakeSupport))
	}
	return out, rows.Err()
}

func rawReceipt(v rawMapping) map[string]any {
	return map[string]any{"mapping_id": v.ID, "guest_port": v.GuestPort, "public_port": v.PublicPort, "revision": v.Revision,
		"protocols": rawProtocolNames(v.Protocols)}
}

type rawIngressRequest struct {
	Protocols []string `json:"protocols,omitempty"`
}

func decodeRawIngress(r *http.Request) (port uint16, req rawIngressRequest, flags int, err error) {
	guest, err := strconv.ParseUint(r.PathValue("port"), 10, 16)
	if err != nil || guest == 0 {
		return 0, req, 0, registry.ErrInvalid
	}
	if err := decode(r, &req); err != nil {
		return 0, req, 0, err
	}
	flags, valid := rawProtocolFlags(req.Protocols)
	if !valid || r.Method == http.MethodDelete && len(req.Protocols) != 0 {
		return 0, req, 0, registry.ErrInvalid
	}
	return uint16(guest), req, flags, nil
}

func (s *Server) rawIngressRoutes() {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		s.route(method+" /v1/machines/{machine}/ingress/raw/{port}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			mid := r.PathValue("machine")
			if err := p.Authorize(auth.ActionManage, mid); err != nil {
				return err
			}
			guest, req, flags, err := decodeRawIngress(r)
			if err != nil {
				return err
			}
			expected := int64(0)
			if r.Header.Get("If-Match") != "" || r.Method == http.MethodDelete {
				expected, err = revision(r)
				if err != nil {
					return err
				}
			}
			err = s.mutate(w, r, p, req, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				return s.mutateRawMapping(ctx, tx, mid, guest, flags, expected, r.Method == http.MethodDelete)
			})
			if err == nil {
				s.notifyRawIngress()
			}
			return err
		})
	}
}

func (s *Server) mutateRawMapping(ctx context.Context, tx *sql.Tx, mid string, guest uint16, flags int, expected int64, remove bool) (registry.MutationResult, error) {
	if !remove && s.Config.Gateway.RawPublicHost == "" {
		return registry.MutationResult{}, &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "configure the raw ingress public host and port range"}
	}
	if err := liveIngressMachine(ctx, tx, mid); err != nil {
		return registry.MutationResult{}, err
	}
	v, err := readRawMapping(tx.QueryRowContext(ctx, "SELECT "+rawFields+" FROM machine_raw_ports WHERE machine_id=? AND guest_port=?", mid, guest))
	switch {
	case errors.Is(err, sql.ErrNoRows) && !remove && expected == 0:
		v, err = s.allocateRawPort(ctx, tx, mid, guest, flags)
	case err != nil:
	case expected != v.Revision:
		err = registry.ErrRevision
	case remove:
		_, err = tx.ExecContext(ctx, "DELETE FROM machine_raw_ports WHERE mapping_id=?", v.ID)
	case flags != v.Protocols:
		if err = s.tryRawBind(v.PublicPort, flags&^v.Protocols); err == nil {
			v.Revision++
			v.Protocols = flags
			_, err = tx.ExecContext(ctx, "UPDATE machine_raw_ports SET protocols=?,revision=? WHERE mapping_id=?", flags, v.Revision, v.ID)
		}
	}
	if err != nil {
		return registry.MutationResult{}, err
	}
	out := rawReceipt(v)
	if remove {
		out["deleted"] = true
	} else {
		out["public_endpoint"] = net.JoinHostPort(s.rawEndpointHost(ctx, mid), strconv.Itoa(int(v.PublicPort)))
	}
	err = registry.AppendEvent(ctx, tx, "machine", mid, "", map[string]any{"action": "raw_ingress", "mapping": out}, false)
	return registry.MutationResult{Response: lifecycle.JSON(out)}, err
}

func (s *Server) rawEndpointHost(ctx context.Context, machine string) string {
	if vpn, err := s.vpnForMachine(ctx, machine); err == nil && vpn.ID != "" {
		if host := s.machineWebHost(ctx, machine); host != "" {
			return host
		}
		return vpn.Address
	}
	return s.Config.Gateway.RawPublicHost
}

func (s *Server) rawAddress(port uint16) string {
	host, _, _ := net.SplitHostPort(s.Config.API.Listen)
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}

func (s *Server) tryRawBind(port uint16, flags int) error {
	for _, name := range rawProtocolNames(flags) {
		l, err := bindRaw(name, s.rawAddress(port))
		if err != nil {
			return &lifecycle.Failure{Code: "PUBLIC_PORT_UNAVAILABLE", Message: "a raw ingress listener cannot bind the public port"}
		}
		defer l.Close()
	}
	return nil
}

type rawSocket interface{ Close() error }

func bindRaw(protocol, address string) (rawSocket, error) {
	if protocol == "tcp" {
		return net.Listen("tcp", address)
	}
	addr, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, err
	}
	return net.ListenUDP("udp", addr)
}

func (s *Server) allocateRawPort(ctx context.Context, tx *sql.Tx, mid string, guest uint16, flags int) (rawMapping, error) {
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM machine_raw_ports WHERE machine_id=?", mid).Scan(&count); err != nil {
		return rawMapping{}, err
	}
	if count >= s.Config.Gateway.RawLimit {
		return rawMapping{}, &lifecycle.Failure{Code: "RESOURCE_EXHAUSTED", Message: "raw ingress limit reached for this machine"}
	}
	id, err := registry.NewID("raw_")
	if err != nil {
		return rawMapping{}, err
	}
	pool := s.Config.Gateway.RawPortRange
	for i := pool[0]; i <= pool[1]; i++ {
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_raw_ports WHERE public_port=?
			UNION ALL SELECT 1 FROM services WHERE public_port=?)`, i, i).Scan(&taken); err != nil {
			return rawMapping{}, err
		}
		if taken || s.tryRawBind(uint16(i), rawTCP|rawUDP) != nil {
			continue
		}
		v := rawMapping{id, mid, guest, uint16(i), flags, 1}
		_, err := tx.ExecContext(ctx, "INSERT INTO machine_raw_ports VALUES(?,?,?,?,?,?)", mid, guest, i, flags, 1, id)
		return v, err
	}
	return rawMapping{}, &lifecycle.Failure{Code: "RESOURCE_EXHAUSTED", Message: "raw public port range is full or occupied"}
}

func (s *Server) reconcileRawIngress(ctx context.Context) {
	ctx = s.withAuthWatch(ctx)
	defer s.ingress.raw.Range(func(key, value any) bool { value.(*rawListener).stop(); s.ingress.raw.Delete(key); return true })
	slots := make(chan struct{}, s.Config.Gateway.MaxConnections)
	for {
		changed, release := s.DB.Watch("events")
		retrySoon := s.reconcileRawIngressOnce(ctx, slots)
		wait := 30 * time.Second
		if retrySoon {
			wait = 2 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			release()
			return
		case <-changed:
			timer.Stop()
		case <-s.rawIngressWake:
			timer.Stop()
		case <-timer.C:
		}
		release()
	}
}

func (s *Server) reconcileRawIngressOnce(ctx context.Context, slots chan struct{}) bool {
	// Machines are soft-deleted. Flow checks reject the deleted binding
	// immediately, and the reconciler releases its durable port reservation.
	_, _ = s.DB.DB().ExecContext(ctx, `DELETE FROM machine_raw_ports WHERE machine_id IN
		(SELECT id FROM machines WHERE deleted_at IS NOT NULL)`)
	if s.Config.Gateway.RawPublicHost == "" {
		return false
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+rawFields+" FROM machine_raw_ports")
	if err != nil {
		return true
	}
	desired := map[rawListenerKey]rawMapping{}
	for rows.Next() {
		v, err := readRawMapping(rows)
		if err != nil {
			rows.Close()
			return true
		}
		for _, protocol := range rawProtocolNames(v.Protocols) {
			desired[rawListenerKey{v.ID, protocol}] = v
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return true
	}
	rows.Close()
	retrySoon := false
	listening := make(map[rawListenerKey]organizationVPN)
	for key, mapping := range desired {
		if vpn, err := s.vpnForMachine(ctx, mapping.MachineID); err == nil {
			listening[key] = vpn
		} else {
			retrySoon = true
		}
	}
	s.ingress.raw.Range(func(key, value any) bool {
		l := value.(*rawListener)
		l.mu.Lock()
		failed := l.failed
		l.mu.Unlock()
		if vpn, ok := listening[key.(rawListenerKey)]; !ok || failed || l.vpn != vpn {
			l.stop()
			s.ingress.raw.Delete(key)
		}
		return true
	})
	for key, v := range desired {
		if _, ok := s.ingress.raw.Load(key); ok {
			continue
		}
		vpn, ok := listening[key]
		if !ok {
			continue
		}
		child, cancel := context.WithCancel(ctx)
		l := &rawListener{stop: cancel, mapping: v, vpn: vpn}
		var socket rawSocket
		var err error
		if vpn.ID != "" {
			socket, err = vpn.listenRaw(ctx, key.Protocol, v.PublicPort)
		} else {
			socket, err = bindRaw(key.Protocol, s.rawAddress(v.PublicPort))
		}
		if err != nil {
			l.failed = true
			retrySoon = true
			s.ingress.raw.Store(key, l)
			continue
		}
		// Close synchronously when removing a listener so its port can be reused.
		l.stop = func() { cancel(); _ = socket.Close() }
		s.ingress.raw.Store(key, l)
		go func() {
			defer socket.Close()
			dial := func(ctx context.Context) (net.Conn, func(context.Context) error, func(), error) {
				return s.dialRaw(ctx, key, l)
			}
			switch socket := socket.(type) {
			case *net.UDPConn:
				gateway.RawUDP(child, socket, slots, dial)
			case net.Listener:
				s.serveRawTCP(child, socket, slots, dial)
			}
			l.mu.Lock()
			l.failed = true
			l.mu.Unlock()
			s.notifyRawIngress()
		}()
	}
	return retrySoon
}

func (s *Server) serveRawTCP(ctx context.Context, listener net.Listener, slots chan struct{}, dial gateway.RawDatagramDial) {
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				defer client.Close()
				backend, check, release, err := dial(ctx)
				if err == nil {
					defer release()
					gateway.RawTCP(ctx, client, backend, check)
				}
			}()
		default:
			client.Close()
		}
	}
}

func (s *Server) currentRawMapping(ctx context.Context, id string) (rawMapping, error) {
	return readRawMapping(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+rawFields+" FROM machine_raw_ports WHERE mapping_id=?", id))
}

func (s *Server) dialRaw(ctx context.Context, key rawListenerKey, l *rawListener) (net.Conn, func(context.Context) error, func(), error) {
	admission, cancel := context.WithTimeout(ctx, time.Duration(s.Config.Gateway.WaitSeconds)*time.Second)
	defer cancel()
	v, err := s.currentRawMapping(admission, key.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	flag, _ := rawProtocolFlags([]string{key.Protocol})
	if v.Protocols&flag == 0 {
		return nil, nil, nil, registry.ErrRevision
	}
	m, err := s.DB.GetMachine(admission, v.MachineID)
	if err != nil {
		return nil, nil, nil, err
	}
	if m.DeletedAt != nil || m.CurrentBinding == nil {
		return nil, nil, nil, registry.ErrConflict
	}
	b := *m.CurrentBinding
	checkMapping := func(ctx context.Context) error {
		if err := s.checkMachineVPN(ctx, v.MachineID, l.vpn); err != nil {
			return err
		}
		fresh, err := s.currentRawMapping(ctx, key.ID)
		if err != nil {
			return err
		}
		if fresh != v {
			return registry.ErrRevision
		}
		ctl, err := s.DB.Control(ctx)
		if err != nil {
			return err
		}
		if ctl.Maintenance {
			return registry.ErrMaintenance
		}
		return nil
	}
	if err := checkMapping(admission); err != nil {
		return nil, nil, nil, err
	}
	var release func()
	switch servicePower(&b) {
	case registry.PowerRunning:
		// The existing data path does not require a wake on a running machine.
		release = func() {}
	case registry.PowerStandby:
		b, release, err = s.AccessAt(admission, auth.Principal{}, v.MachineID, lifecycle.AccessEndpoint{
			Trigger: lifecycle.RawIngressTrigger, Revision: v.Revision, PublicIngress: true, Reauthorize: checkMapping,
		})
		if err != nil {
			return nil, nil, nil, err
		}
	default:
		return nil, nil, nil, registry.ErrConflict
	}
	ready := false
	defer func() {
		if !ready {
			release()
		}
	}()
	check := func(ctx context.Context) error {
		if err := checkMapping(ctx); err != nil {
			return err
		}
		return s.currentIngressBinding(ctx, b)
	}
	record := func(state string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.mapping.Revision != v.Revision || l.observedBinding.ID != b.ID || l.observedBinding.ExecutionRef() != b.ExecutionRef() ||
			l.observedBinding.BundleRoute() != b.BundleRoute() || l.upstream != "application_responded" || state != "unobserved" {
			l.mapping, l.observedBinding, l.upstream = v, b, state
		}
	}
	if err := check(admission); err != nil {
		return nil, nil, nil, err
	}
	adapter, err := s.ForBinding(b)
	if err != nil {
		record("unreachable")
		return nil, nil, nil, err
	}
	worker := workerclient.ForAdapter(adapter, b.RuntimeBundleID)
	if worker == nil {
		record("unreachable")
		return nil, nil, nil, &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "raw ingress requires a Worker-managed network attachment"}
	}
	attachment, err := workerServiceAttachment(admission, worker, b)
	if err != nil {
		record("unreachable")
		return nil, nil, nil, err
	}
	conn, err := worker.DialAttachment(admission, attachment, v.GuestPort, key.Protocol)
	if err != nil {
		record("unreachable")
		return nil, nil, nil, err
	}
	if err := check(admission); err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	if key.Protocol == "tcp" {
		record("connected")
	} else {
		record("unobserved")
	}
	conn = rawObservedConn{conn, func() {
		if check(ctx) == nil {
			record("application_responded")
		}
	}}
	ready = true
	return conn, check, release, nil
}

type rawObservedConn struct {
	net.Conn
	respond func()
}

func (c rawObservedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 || err == nil {
		c.respond()
	}
	return n, err
}
func (c rawObservedConn) CloseWrite() error {
	if writer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return writer.CloseWrite()
	}
	return c.Conn.Close()
}

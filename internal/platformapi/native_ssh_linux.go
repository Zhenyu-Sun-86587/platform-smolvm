package platformapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type nativeSSHEndpoint struct {
	Machine string `json:"machine_id"`
	Name    string `json:"name"`
	Host    string `json:"hostname"`
	Port    int    `json:"port"`
	HostKey string `json:"host_key"`
}

type nativeSSHListener struct {
	nativeSSHEndpoint
	stop context.CancelFunc
}

func (s *Server) nativeSSHRoutes() {
	s.route("GET /v1/ssh-endpoints", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		items := []nativeSSHEndpoint{}
		ctx := r.Context()
		if s.Config.Gateway.SSH.ListenIP != "" && p.DeviceID != "" {
			machines, err := s.DB.ListOrganizationMachines(ctx, p.OrganizationID, p.ID)
			if err != nil {
				return err
			}
			disabledSSH := map[string]bool{}
			rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT machine_id FROM machine_ingress WHERE ssh_enabled=0")
			if err != nil {
				return err
			}
			for rows.Next() {
				var mid string
				if err := rows.Scan(&mid); err != nil {
					rows.Close()
					return err
				}
				disabledSSH[mid] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			// Organization visibility was enforced by ListOrganizationMachines above;
			// avoid an N+1 MachineVisible DB lookup per endpoint on discovery.
			scopeCheck := p
			scopeCheck.MachineAccess = nil
			for _, m := range machines {
				entry, live := s.nativeSSH.Load(m.ID)
				if !live || !scopeCheck.Allows(auth.ActionManage, m.ID) || disabledSSH[m.ID] {
					continue
				}
				ep := entry.(*nativeSSHListener).nativeSSHEndpoint
				ep.Name = m.Name
				items = append(items, ep)
			}
		}
		return write(w, http.StatusOK, map[string]any{"enabled": s.Config.Gateway.SSH.ListenIP != "", "device": p.DeviceID != "", "items": items})
	})
}

func (s *Server) runMachineEntrances(ctx context.Context) {
	slots := make(chan struct{}, s.Config.Gateway.MaxConnections)
	listenerFailed := make(chan struct{}, 1)
	defer s.nativeSSH.Range(func(k, v any) bool {
		v.(*nativeSSHListener).stop()
		s.nativeSSH.Delete(k)
		return true
	})
	var delay time.Duration
	for ctx.Err() == nil {
		// Subscribe before reading committed state, including on startup, so
		// a transaction racing this pass can't leave an entrance stranded.
		changed, release := s.DB.Watch("events")
		err := s.reconcileMachineHostnames(ctx)
		if s.Config.Gateway.SSH.ListenIP != "" && ctx.Err() == nil {
			err = errors.Join(err, s.reconcileNativeSSH(ctx, slots, listenerFailed))
		}
		var retry *time.Timer
		var retryAt <-chan time.Time
		if err != nil && ctx.Err() == nil {
			slog.Warn("reconcile machine entrances", "error", err)
			delay = min(max(2*delay, time.Second), 30*time.Second)
			retry = time.NewTimer(delay)
			retryAt = retry.C
		} else {
			delay = 0
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-listenerFailed:
		case <-retryAt:
		}
		release()
		if retry != nil {
			retry.Stop()
		}
	}
}

func (s *Server) reconcileNativeSSH(ctx context.Context, slots chan struct{}, listenerFailed chan<- struct{}) error {
	// Reconciliation needs only the committed entrance and template, not
	// machine views, operation locks, or runtime observations.
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT m.id,m.template_id,h.label
		FROM machine_hostnames h JOIN machines m ON m.id=h.machine_id
		WHERE m.deleted_at IS NULL ORDER BY m.name,m.id`)
	if err != nil {
		return err
	}
	type entrance struct{ id, template, label string }
	var machines []entrance
	for rows.Next() {
		var m entrance
		if err := rows.Scan(&m.id, &m.template, &m.label); err != nil {
			rows.Close()
			return err
		}
		machines = append(machines, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	eligible := map[string]bool{}
	profiles := map[string]bool{}
	for _, m := range machines {
		managed, known := profiles[m.template]
		if !known {
			managed, err = s.managedSSHProfile(ctx, m.template)
			if err != nil {
				return err
			}
			profiles[m.template] = managed
		}
		eligible[m.id] = managed
	}
	s.nativeSSH.Range(func(k, v any) bool {
		if !eligible[k.(string)] {
			v.(*nativeSSHListener).stop()
			s.nativeSSH.Delete(k)
		}
		return true
	})
	const retired = `FROM machine_ssh_endpoints WHERE machine_id IN (SELECT id FROM machines WHERE deleted_at IS NOT NULL)`
	var cleanup bool
	if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+retired+`)`).Scan(&cleanup); err != nil {
		return err
	}
	if cleanup {
		if _, err := s.DB.DB().ExecContext(ctx, `DELETE `+retired); err != nil {
			return err
		}
	}
	var failures error
	for _, m := range machines {
		if _, live := s.nativeSSH.Load(m.id); live || !eligible[m.id] {
			continue
		}
		ep := nativeSSHEndpoint{Machine: m.id, Host: m.label + "." + s.Config.Gateway.AppsDomain}
		if err := s.startNativeSSHEndpoint(ctx, ep, slots, listenerFailed); err != nil {
			failures = errors.Join(failures, fmt.Errorf("machine %s: %w", m.id, err))
		}
	}
	return failures
}

func (s *Server) startNativeSSHEndpoint(ctx context.Context, ep nativeSSHEndpoint, slots chan struct{}, listenerFailed chan<- struct{}) error {
	cfg := s.Config.Gateway.SSH
	mid := ep.Machine
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT port FROM machine_ssh_endpoints WHERE machine_id=?`, mid).Scan(&ep.Port)
	var l net.Listener
	listen := func(port int) (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(cfg.ListenIP, strconv.Itoa(port)))
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Read and bind without holding the registry writer. Only record a
		// port after it binds and the machine is confirmed live in the write.
		used := make(map[int]bool)
		rows, readErr := s.DB.ReadDB().QueryContext(ctx, `SELECT port FROM machine_ssh_endpoints WHERE port BETWEEN ? AND ?`, cfg.Ports[0], cfg.Ports[1])
		if readErr != nil {
			return readErr
		}
		for rows.Next() {
			var port int
			if err := rows.Scan(&port); err != nil {
				rows.Close()
				return err
			}
			used[port] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for port := cfg.Ports[0]; port <= cfg.Ports[1] && ctx.Err() == nil; port++ {
			if !used[port] {
				l, _ = listen(port)
			}
			if l != nil {
				ep.Port = port
				break
			}
		}
		if l == nil {
			return errors.New("no SSH port available")
		}
		if err = s.DB.Write(ctx, func(tx *sql.Tx) error {
			if err := liveIngressMachine(ctx, tx, mid); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO machine_ssh_endpoints(machine_id,port) VALUES(?,?)`, mid, ep.Port)
			return err
		}); err != nil {
			l.Close()
			return err
		}
	} else if err == nil {
		// Keep the assignment stable on restart; fail closed if operators
		// change the range to exclude a previously published port.
		if ep.Port < cfg.Ports[0] || ep.Port > cfg.Ports[1] {
			return errors.New("assigned SSH port is outside the configured range")
		}
		l, err = listen(ep.Port)
	}
	if err != nil {
		return err
	}
	raw, public, err := s.SSHHostKey(mid)
	if err != nil {
		l.Close()
		return err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	clear(raw)
	if err != nil {
		l.Close()
		return err
	}
	ep.HostKey = strings.TrimSpace(string(public))
	active, cancel := context.WithCancel(ctx)
	stop := func() { cancel(); l.Close() }
	entry := &nativeSSHListener{ep, stop}
	s.nativeSSH.Store(mid, entry)
	go func() {
		defer func() {
			failed := active.Err() == nil
			stop()
			if s.nativeSSH.CompareAndDelete(mid, entry) && failed {
				select {
				case listenerFailed <- struct{}{}:
				default:
				}
			}
		}()
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				go func() {
					defer func() { <-slots }()
					s.serveNativeSSH(active, conn, ep, signer)
				}()
			default:
				conn.Close()
			}
		}
	}()
	// The create event may have reached clients before the TCP port bound.
	// Notify watchers again when discovery can actually return the endpoint.
	if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
		if err := liveIngressMachine(ctx, tx, mid); err != nil {
			return err
		}
		return registry.AppendEvent(ctx, tx, "machine", mid, "", map[string]string{"action": "ssh_endpoint_ready"}, false)
	}); err != nil {
		stop()
		s.nativeSSH.CompareAndDelete(mid, entry)
		return err
	}
	return nil
}

// A linked device key gives no more authority than the device's current
// manage credential. The requested machine chooses the organization; the
// last organization selected in a web or CLI session is not a routing input.
func (s *Server) nativeSSHPrincipal(ctx context.Context, mid, key, keyID, credential string) (auth.Principal, string, error) {
	p := auth.Principal{Scope: auth.Scope{Access: auth.AccessManage}}
	var id string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT p.id,d.id,d.credential_id,o.organization_id,k.id
		FROM credentials k JOIN devices d ON d.id=json_extract(k.scope_json,'$.account_device_id') AND d.principal_id=k.principal_id
		JOIN credentials c ON c.id=d.credential_id AND c.principal_id=d.principal_id
		JOIN principals p ON p.id=d.principal_id
		JOIN machine_ownership o ON o.machine_id=?
		JOIN organization_members om ON om.organization_id=o.organization_id AND om.principal_id=p.id
		JOIN machines m ON m.id=o.machine_id AND m.deleted_at IS NULL
		WHERE k.kind='ssh_public_key' AND k.public_material=? AND k.revoked_at IS NULL
		AND (k.expires_at IS NULL OR k.expires_at>?) AND c.revoked_at IS NULL AND c.expires_at>?
		AND json_extract(c.scope_json,'$.access')='manage' AND COALESCE(json_extract(c.scope_json,'$.machine_id'),'')=''
		AND p.disabled=0 AND (o.visibility='shared' OR o.owner_principal_id=p.id)
		AND (?='' OR (k.id=? AND c.id=?)) ORDER BY k.id LIMIT 1`,
		mid, key, time.Now().UnixMilli(), time.Now().UnixMilli(), keyID, keyID, credential).
		Scan(&p.ID, &p.DeviceID, &p.CredentialID, &p.OrganizationID, &id)
	if errors.Is(err, sql.ErrNoRows) {
		err = auth.ErrForbidden
	}
	return p, id, err
}

func (s *Server) serveNativeSSH(parent context.Context, conn net.Conn, ep nativeSSHEndpoint, host ssh.Signer) {
	defer conn.Close()
	stop := context.AfterFunc(parent, func() { conn.Close() })
	defer stop()
	login, cancelLogin := context.WithTimeout(parent, 10*time.Second)
	defer cancelLogin()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	server := &ssh.ServerConfig{MaxAuthTries: 3, PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != systemdebian.WorkspaceUser && meta.User() != "root" {
			return nil, auth.ErrForbidden
		}
		public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		p, keyID, err := s.nativeSSHPrincipal(login, ep.Machine, public, "", "")
		if err != nil {
			return nil, auth.ErrForbidden
		}
		version, err := s.sshIngressRevision(login, ep.Machine)
		if err != nil {
			return nil, auth.ErrForbidden
		}
		return &ssh.Permissions{Extensions: map[string]string{"key": public, "key_id": keyID, "credential": p.CredentialID, "ssh_revision": strconv.FormatInt(version, 10)}}, nil
	}}
	server.AddHostKey(host)
	down, channels, requests, err := ssh.NewServerConn(conn, server)
	cancelLogin()
	if err != nil {
		return
	}
	defer down.Close()
	_ = conn.SetDeadline(time.Time{})
	go ssh.DiscardRequests(requests)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() { _ = down.Wait(); cancel() }()
	admission, done := context.WithTimeout(ctx, time.Duration(s.Config.Gateway.WaitSeconds)*time.Second)
	defer done()
	credentials := down.Permissions.Extensions
	mid := ep.Machine
	p, _, err := s.nativeSSHPrincipal(admission, mid, credentials["key"], credentials["key_id"], credentials["credential"])
	if err != nil {
		return
	}
	version, _ := strconv.ParseInt(credentials["ssh_revision"], 10, 64)
	authorized := func(ctx context.Context) error {
		if err := s.checkSSHIngress(ctx, mid, version); err != nil {
			return err
		}
		_, _, err := s.nativeSSHPrincipal(ctx, mid, credentials["key"], credentials["key_id"], credentials["credential"])
		return err
	}
	before, worker, err := s.managedSSHBinding(admission, mid)
	if err != nil {
		return
	}
	b, release, err := s.AccessAt(admission, p, mid, lifecycle.AccessEndpoint{Trigger: "api_access", Revision: 1,
		Reauthorize: func(ctx context.Context) error {
			if err := authorized(ctx); err != nil {
				return err
			}
			_, err := s.currentManagedSSHBinding(ctx, before)
			return err
		}})
	if err != nil {
		return
	}
	defer release()
	check := func(ctx context.Context) error {
		if err := authorized(ctx); err != nil {
			return err
		}
		return s.checkManagedSSHExecution(ctx, p, b, ep.HostKey)
	}
	if err := s.awaitManagedSSHIdentity(admission, b); err != nil {
		return
	}
	env, err := s.resolveEnvironment(admission, b, nil)
	if err != nil {
		return
	}
	_, endSource, err := s.issueLiveBridgeSource(bridgeSSHStream, p, b, &env.Values, check)
	if err != nil {
		return
	}
	defer endSource()
	agent, err := worker.OpenScopedGuest(admission, lifecycle.WorkerExecution(b))
	if err != nil {
		return
	}
	defer agent.Close()
	// The upstream gets only a per-connection key. The client's private key
	// never leaves their device and no registered user key is copied to disk.
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	defer clear(clientKey)
	ephemeral, err := ssh.NewSignerFromKey(clientKey)
	if err != nil {
		return
	}
	private, _, err := s.SSHHostKey(mid)
	if err != nil {
		return
	}
	stream, err := execbridge.OpenManagedSSHD(admission, agent, ephemeral.PublicKey(), private, env.Values, check)
	clear(private)
	if err != nil {
		return
	}
	defer stream.Close()
	transport, bridge := net.Pipe()
	defer transport.Close()
	defer bridge.Close()
	go func() { _, _ = io.Copy(stream, bridge); _ = stream.CloseWrite() }()
	go func() {
		_ = stream.Send(func(data []byte) error { _, err := bridge.Write(data); return err })
		bridge.Close()
	}()
	_ = transport.SetDeadline(time.Now().Add(10 * time.Second))
	up, incoming, global, err := ssh.NewClientConn(transport, ep.Host, &ssh.ClientConfig{
		User: down.User(), Auth: []ssh.AuthMethod{ssh.PublicKeys(ephemeral)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
	})
	if err != nil {
		return
	}
	defer up.Close()
	_ = transport.SetDeadline(time.Time{})
	done()
	go ssh.DiscardRequests(global)
	go func() {
		for c := range incoming {
			_ = c.Reject(ssh.Prohibited, "reverse forwarding is disabled")
		}
	}()
	stopDown := context.AfterFunc(ctx, func() { down.Close(); up.Close() })
	defer stopDown()
	go gateway.RecheckWhileActive(s.withAuthWatch(ctx), check, func(error) { cancel() })
	relayNativeSSH(ctx, up, channels, check)
}

func relayNativeSSH(ctx context.Context, up ssh.Conn, channels <-chan ssh.NewChannel, check func(context.Context) error) {
	upstreamDone := make(chan struct{})
	go func() { _ = up.Wait(); close(upstreamDone) }()
	var active sync.WaitGroup
	defer active.Wait()
	for {
		var ch ssh.NewChannel
		select {
		case <-ctx.Done():
			return
		case <-upstreamDone:
			// Drain channel output and exit-status already received from the Guest.
			return
		case incoming, ok := <-channels:
			if !ok {
				return
			}
			ch = incoming
		}
		if ch.ChannelType() != "session" && ch.ChannelType() != "direct-tcpip" || check(ctx) != nil {
			_ = ch.Reject(ssh.Prohibited, "SSH channel not available")
			continue
		}
		out, outRequests, err := up.OpenChannel(ch.ChannelType(), ch.ExtraData())
		if err != nil {
			_ = ch.Reject(ssh.ConnectionFailed, "Guest refused the SSH channel")
			continue
		}
		in, inRequests, err := ch.Accept()
		if err != nil {
			out.Close()
			continue
		}
		active.Go(func() {
			defer in.Close()
			defer out.Close()
			go forwardSSHRequests(out, inRequests)
			requestsDone := make(chan struct{})
			go func() { forwardSSHRequests(in, outRequests); close(requestsDone) }()
			go copySSHChannel(out, in)
			copySSHChannel(in, out)
			<-requestsDone
		})
	}
}

func copySSHChannel(dst, src ssh.Channel) {
	var streams sync.WaitGroup
	streams.Go(func() { _, _ = io.Copy(dst.Stderr(), src.Stderr()) })
	_, _ = io.Copy(dst, src)
	streams.Wait()
	_ = dst.CloseWrite()
}

func forwardSSHRequests(dst ssh.Channel, requests <-chan *ssh.Request) {
	for req := range requests {
		ok, err := dst.SendRequest(req.Type, req.WantReply, req.Payload)
		if req.WantReply {
			_ = req.Reply(ok && err == nil, nil)
		}
	}
}

package platformapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
)

func nativeFixtureSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestNativeSSHPortAndAuthentication(t *testing.T) {
	s, owner := managedSSHTunnelFixture(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	const machine = "m_0123456789abcdef0123456789abcdef"
	const host = "machine.apps.example.test"
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	port := probe.Addr().(*net.TCPAddr).Port
	s.Config.Gateway.WaitSeconds = 1
	s.Config.Gateway.AppsDomain = "apps.example.test"
	s.Config.Gateway.SSH = config.SSHIngress{ListenIP: "127.0.0.1", Ports: []int{port, port}}
	slots := make(chan struct{}, 4)
	defer s.nativeSSH.Range(func(_, v any) bool { v.(*nativeSSHListener).stop(); return true })
	reconcile := func() {
		t.Helper()
		if err := s.reconcileNativeSSH(ctx, slots, nil); err != nil {
			t.Fatal(err)
		}
	}
	mutate := func(query string, params ...any) {
		t.Helper()
		if _, err := s.DB.DB().ExecContext(ctx, query, params...); err != nil {
			t.Fatal(err)
		}
	}
	endpoint := func(id string) *nativeSSHListener {
		t.Helper()
		v, ok := s.nativeSSH.Load(id)
		if !ok {
			t.Fatalf("missing SSH listener for %s", id)
		}
		return v.(*nativeSSHListener)
	}
	mutate(`UPDATE machines SET name='Retired fixture',deleted_at=1 WHERE id='m_managed_ssh'`)
	addMachine := func(id string) {
		t.Helper()
		mutate(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES(?,'Machine','system',1,1,'running','{}','{}',0)`, id)
		fixtureOwnsMachines(t, s.DB, id)
		if err := s.reconcileMachineHostnames(ctx); err != nil {
			t.Fatal(err)
		}
	}
	addMachine(machine)
	client, wrong := nativeFixtureSigner(t), nativeFixtureSigner(t)
	expires := time.Now().Add(time.Hour)
	var credential auth.Token
	var bearer string
	err = s.DB.Write(ctx, func(tx *sql.Tx) error {
		var err error
		credential, bearer, err = s.Auth.IssueTokenTx(ctx, tx, owner, "SSH test device", owner.Scope, &expires)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO devices(id,principal_id,credential_id,label,platform,client_version,created_at,last_seen_at)
			VALUES('device_ssh',?,?,'test','test','test',1,1)`, owner.ID, credential.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(client.PublicKey())))
	mutate(`INSERT INTO credentials(id,principal_id,kind,digest,scope_json,public_material,label,created_at)
		VALUES('key_ssh',?,'ssh_public_key','ssh-fixture','{"account_device_id":"device_ssh"}',?,'test',1)`, owner.ID, public)
	get := func(path string, dst any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, s.Config.API.PublicOrigin+path, nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), dst); w.Code != http.StatusOK || err != nil {
			t.Fatalf("GET %s: %d %s (%v)", path, w.Code, w.Body.String(), err)
		}
	}
	var discovery struct {
		Items []nativeSSHEndpoint `json:"items"`
	}
	// An occupied TCP port can't delay or change the HTTPS address or be
	// advertised to SSH clients. Reconciliation will retry it later.
	if err := s.reconcileNativeSSH(ctx, slots, nil); err == nil || !strings.Contains(err.Error(), "no SSH port available") {
		t.Fatalf("expected a retryable bind failure, got %v", err)
	}
	get("/v1/ssh-endpoints", &discovery)
	if len(discovery.Items) != 0 {
		t.Fatalf("advertised an occupied SSH port: %+v", discovery.Items)
	}
	var machineResponse machineView
	get("/v1/machines/"+machine, &machineResponse)
	if machineResponse.WebURL != "https://"+host {
		t.Fatalf("machine Web URL without SSH: %q", machineResponse.WebURL)
	}
	_ = probe.Close()
	reconcile()
	first := endpoint(machine)
	get("/v1/ssh-endpoints", &discovery)
	if len(discovery.Items) != 1 || "https://"+discovery.Items[0].Host != machineResponse.WebURL || discovery.Items[0].Port != port {
		t.Fatalf("SSH discovery does not match machine Web URL: %+v", discovery.Items)
	}
	trusted, _, _, _, err := ssh.ParseAuthorizedKey([]byte(first.HostKey))
	if err != nil {
		t.Fatal(err)
	}
	dial := func(user string, key ssh.Signer) error {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		handshake, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
			User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(trusted),
		})
		if err == nil {
			_ = ssh.NewClient(handshake, channels, requests).Close()
		}
		return err
	}
	assertDenied := func(user string, key ssh.Signer) {
		t.Helper()
		if err := dial(user, key); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
			t.Fatalf("expected public key denial for %s, got %v", user, err)
		}
	}
	assertDenied("pock", wrong)
	assertDenied("dev", client)
	var operations int
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("unauthenticated clients triggered work: %d, %v", operations, err)
	}
	for _, user := range []string{"pock", "root"} {
		if err := dial(user, client); err != nil {
			t.Fatalf("SSH authentication for %s: %v", user, err)
		}
	}
	mutate(`DELETE FROM organization_members WHERE principal_id=?`, owner.ID)
	assertDenied("pock", client)
	mutate(`INSERT INTO organization_members(organization_id,principal_id,role,created_at)
		SELECT organization_id,?,'owner',1 FROM machine_ownership WHERE machine_id=?`, owner.ID, machine)
	mutate(`INSERT INTO machine_ingress(machine_id,revision,https_mode,https_port,https_protocol,ssh_enabled,ssh_revision,bot_protection)
		VALUES(?,1,'auto',0,'',0,2,'off')`, machine)
	assertDenied("pock", client)
	mutate(`UPDATE machine_ingress SET ssh_enabled=1,ssh_revision=3 WHERE machine_id=?`, machine)
	mutate(`UPDATE credentials SET revoked_at=2 WHERE id=?`, credential.ID)
	assertDenied("pock", client)
	mutate(`UPDATE machines SET name='renamed' WHERE id=?`, machine)
	reconcile()
	if current := endpoint(machine); current.nativeSSHEndpoint != first.nativeSSHEndpoint {
		t.Fatal("rename replaced assigned address")
	}
	s.nativeSSH.Delete(machine)
	first.stop()
	reconcile()
	if current := endpoint(machine); current.nativeSSHEndpoint != first.nativeSSHEndpoint {
		t.Fatal("listener restart replaced assigned address")
	}
	mutate(`UPDATE machines SET deleted_at=3 WHERE id=?`, machine)
	if err := dial("pock", client); err == nil {
		t.Fatal("tombstone still admits SSH")
	}
	const replacement = "m_fedcba9876543210fedcba9876543210"
	addMachine(replacement)
	reconcile()
	if v, found := s.nativeSSH.Load(machine); found {
		t.Fatalf("tombstone retained its listener: %v", v)
	}
	second := endpoint(replacement)
	if second.Port != first.Port || second.Host != "machine-2.apps.example.test" || second.HostKey == first.HostKey {
		t.Fatal(second.nativeSSHEndpoint)
	}
	if err := dial("pock", client); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("stale pin trusted reused port: %v", err)
	}
}

func TestMachineEntrancesRecoverOnStartupAndFollowCommittedChanges(t *testing.T) {
	s, _ := managedSSHTunnelFixture(t)
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	s.Config.Gateway.AppsDomain = "apps.example.test"
	s.Config.Gateway.SSH = config.SSHIngress{ListenIP: "127.0.0.1", Ports: []int{port, port}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runMachineEntrances(ctx)
	}()
	defer func() { cancel(); <-done }()
	waitReady := func(machine, host string) {
		t.Helper()
		deadline, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		if err := s.DB.Until(deadline, "events", func() (bool, error) {
			var published bool
			err := s.DB.ReadDB().QueryRowContext(deadline, `SELECT EXISTS(SELECT 1 FROM events
				WHERE machine_id=? AND json_extract(payload_json,'$.action')='ssh_endpoint_ready')`, machine).Scan(&published)
			return published, err
		}); err != nil {
			t.Fatalf("waiting for %s: %v", host, err)
		}
		entry, live := s.nativeSSH.Load(machine)
		if !live || entry.(*nativeSSHListener).Host != host || s.machineWebHost(ctx, machine) != host {
			t.Fatalf("hostname and live SSH endpoint disagree for %s", host)
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	const prior, next = "m_managed_ssh", "m_after_startup"
	waitReady(prior, "machine.apps.example.test")
	if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET deleted_at=1 WHERE id=?;
			INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES(?,'New Machine','system',1,0,'stopped','{}','{}',0)`, prior, next); err != nil {
			return err
		}
		return registry.AppendEvent(ctx, tx, "machine", next, "", nil, false)
	}); err != nil {
		t.Fatal(err)
	}
	waitReady(next, "new-machine.apps.example.test")
	if _, live := s.nativeSSH.Load(prior); live || s.machineWebHost(ctx, prior) != "" {
		t.Fatal("retired entrance is still visible")
	}
}

func TestNativeSSHRelaysCommandAndExitStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host := nativeFixtureSigner(t)
	fixture := func(handler func(ssh.Conn, <-chan ssh.NewChannel)) *ssh.Client {
		t.Helper()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			nc, err := listener.Accept()
			if err != nil {
				return
			}
			defer nc.Close()
			defer context.AfterFunc(ctx, func() { nc.Close() })()
			conf := &ssh.ServerConfig{NoClientAuth: true}
			conf.AddHostKey(host)
			conn, channels, requests, err := ssh.NewServerConn(nc, conf)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(requests)
			handler(conn, channels)
		}()
		client, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{User: "pock", HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		return client
	}
	up := fixture(func(conn ssh.Conn, channels <-chan ssh.NewChannel) {
		ch, reqs, err := (<-channels).Accept()
		if err != nil {
			return
		}
		defer ch.Close()
		req := <-reqs
		if req == nil || req.Type != "exec" {
			return
		}
		_ = req.Reply(true, nil)
		input, _ := io.ReadAll(ch)
		fmt.Fprintf(ch, "received %s", input)
		fmt.Fprint(ch.Stderr(), "guest diagnostic")
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{23}))
		ch.Close()
		_ = conn.Wait()
	})
	down := fixture(func(_ ssh.Conn, channels <-chan ssh.NewChannel) {
		relayNativeSSH(ctx, up, channels, func(context.Context) error { return nil })
	})
	session, err := down.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	session.Stdin = strings.NewReader("from client")
	var stdout, stderr strings.Builder
	session.Stdout, session.Stderr = &stdout, &stderr
	result, ok := session.Run("test").(*ssh.ExitError)
	if !ok || result.ExitStatus() != 23 || stdout.String() != "received from client" || stderr.String() != "guest diagnostic" {
		t.Fatalf("relayed command: %v stdout=%q stderr=%q", result, stdout.String(), stderr.String())
	}
}

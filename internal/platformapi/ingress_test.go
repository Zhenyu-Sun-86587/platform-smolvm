package platformapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func testIngressServer(t *testing.T) (*Server, string, func(string, ...any)) {
	t.Helper()
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Defaults()
	cfg.Gateway.AppsDomain = "apps.example.test"
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, http.NotFoundHandler())
	mid := "m_" + strings.Repeat("a", 32)
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t", Name: "t", Version: 1, ImageDigest: "sha256:x"}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running) VALUES(?, 'app','t',1,0,'stopped','{}','{}',0)", mid)
	if err := s.reconcileMachineHostnames(ctx); err != nil {
		t.Fatal(err)
	}
	return s, mid, exec
}

func TestIngressSettingsRawRevisionAndSSH(t *testing.T) {
	ctx := context.Background()
	s, mid, _ := testIngressServer(t)
	s.Config.Gateway.RawPublicHost = "127.0.0.1"
	s.Config.Gateway.RawPortRange = []int{45500, 45520}
	p, err := s.Auth.Bootstrap(ctx, "test", "ingress-test-password")
	if err != nil {
		t.Fatal(err)
	}
	ownOrganizationTestMachines(t, s, p, mid)
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, p, "ingress-test", p.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	state, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	request := func(method, path, body string, rev int64, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, s.Config.API.PublicOrigin+"/v1/machines/"+mid+"/ingress"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		n++
		r.Header.Set("Idempotency-Key", "ingress-test-"+strconv.Itoa(n))
		r.Header.Set("If-Control-Epoch", state.ControlEpoch)
		if rev != 0 {
			r.Header.Set("If-Match", strconv.Quote(strconv.FormatInt(rev, 10)))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if got := request(http.MethodGet, "", "", 0, http.StatusOK); !strings.Contains(got, `"bot_protection_available":false`) || !strings.Contains(got, `"https_mode":"auto"`) {
		t.Fatal(got)
	}
	if ssh, err := s.sshIngressRevision(ctx, mid); err != nil || ssh != 1 {
		t.Fatal(ssh, err)
	}
	request(http.MethodPut, "/settings", `{"ssh_enabled":false,"https_mode":"manual","https_port":8080}`, 1, http.StatusOK)
	if err := s.checkSSHIngress(ctx, mid, 1); err == nil {
		t.Fatal("disabled SSH admitted")
	}
	request(http.MethodPut, "/settings", `{"ssh_enabled":true}`, 2, http.StatusOK)
	if err := s.checkSSHIngress(ctx, mid, 1); !errors.Is(err, registry.ErrRevision) {
		t.Fatalf("old SSH flow cannot resume: %v", err)
	}
	request(http.MethodPut, "/settings", `{"bot_protection":"on"}`, 3, http.StatusConflict)
	first := request(http.MethodPut, "/raw/7777", `{}`, 0, http.StatusOK)
	before, err := readRawMapping(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+rawFields+" FROM machine_raw_ports"))
	if err != nil {
		t.Fatal(first, err)
	}
	request(http.MethodPut, "/raw/7777", `{"protocols":["tcp","udp"]}`, 1, http.StatusOK)
	after, err := s.currentRawMapping(ctx, before.ID)
	if err != nil || after.PublicPort != before.PublicPort || after.Protocols != 3 {
		t.Fatal(before, after, err)
	}
	request(http.MethodDelete, "/raw/7777", `{}`, 2, http.StatusOK)
}

type defaultHTTPSTestRuntime struct {
	rt.Adapter
	observation rt.Observation
	observe     func()
}

func (r *defaultHTTPSTestRuntime) Observe(context.Context, string) (rt.Observation, error) {
	if r.observe != nil {
		r.observe()
	}
	return r.observation, nil
}

func TestDefaultHTTPSNewMachineAdmitsVisitorsOnlyOnItsWebOrigin(t *testing.T) {
	ctx := t.Context()
	s, legacy, exec := testIngressServer(t)
	p, err := s.Auth.Bootstrap(ctx, "owner", "public-ingress-password")
	if err != nil {
		t.Fatal(err)
	}
	token := issueScopedToken(t, s, s.DB, p, "create fixture", p.Scope)
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Sandbox-Test") != "" {
			t.Error("platform headers reached the Guest")
		}
		_, _ = w.Write([]byte("guest web response"))
	}))
	t.Cleanup(guest.Close)
	_, port, err := net.SplitHostPort(guest.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	hostPort, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &defaultHTTPSTestRuntime{}
	s.Engine = lifecycle.New(s.DB, rt.NewResolver(runtime, nil), s.Config)
	request := func(r *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d (%s)", r.Method, r.URL, w.Code, want, w.Body)
		}
		return w
	}
	newMachine := httptest.NewRequest(http.MethodPost, s.Config.API.PublicOrigin+"/v1/machines",
		strings.NewReader(`{"name":"public-web-test","template_id":"t"}`))
	newMachine.Header.Set("Authorization", "Bearer "+token)
	newMachine.Header.Set("If-Control-Epoch", control.ControlEpoch)
	newMachine.Header.Set("Idempotency-Key", "new-public-web-test")
	var op registry.Operation
	if err := json.Unmarshal(request(newMachine, http.StatusAccepted).Body.Bytes(), &op); err != nil || op.MachineID == "" || op.BindingID == "" {
		t.Fatalf("create: %+v %v", op, err)
	}
	exec(`UPDATE runtime_bindings SET status='current', observed_state='running',power_state='running' WHERE id=?;
		UPDATE machines SET desired_power='running',current_binding_id=?,binding_generation=1 WHERE id=?;
		DELETE FROM operation_locks WHERE operation_id=?`, op.BindingID, op.BindingID, op.MachineID, op.ID)
	runtime.observation = rt.Observation{State: rt.StateRunning, Labels: map[string]string{"platform.binding": op.BindingID},
		Identity: &rt.Identity{PID: json.RawMessage("42"), StartTime: json.RawMessage("42")},
		Ports:    []rt.Port{{Guest: 8000, Host: uint16(hostPort), Protocol: "tcp"}}}
	const url = "https://public-web-test.apps.example.test"
	if host := s.machineWebHost(ctx, op.MachineID); host != "" {
		t.Fatalf("create published a hostname inline: %s", host)
	}
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusNotFound)
	if err := s.reconcileMachineHostnames(ctx); err != nil {
		t.Fatal(err)
	}
	request(httptest.NewRequest(http.MethodGet, "https://vm-"+strings.TrimPrefix(op.MachineID, "m_")+".apps.example.test/", nil), http.StatusNotFound)
	browser := httptest.NewRequest(http.MethodGet, url+"/", nil)
	browser.Header.Set("Sec-Fetch-Mode", "navigate")
	browser.Header.Set("Sec-Fetch-Dest", "document")
	browser.Header.Set("Accept", "text/html")
	browser.Header.Set("X-Sandbox-Test", "remove me")
	if body := request(browser, http.StatusOK).Body.String(); body != "guest web response" {
		t.Fatal(body)
	}
	request(httptest.NewRequest(http.MethodGet, s.Config.API.PublicOrigin+"/v1/machines/"+op.MachineID, nil), http.StatusUnauthorized)
	request(httptest.NewRequest(http.MethodGet, s.Config.API.PublicOrigin+"/v1/machines/"+op.MachineID+"/ssh-tunnel?managed=1", nil), http.StatusUnauthorized)
	request(httptest.NewRequest(http.MethodPost, url+"/.sandbox/session", nil), http.StatusForbidden)
	request(httptest.NewRequest(http.MethodGet, "https://"+s.machineWebHost(ctx, legacy)+"/", nil), http.StatusUnauthorized)

	s.ingress.botVerifier = &botVerifier{"site", "secret", func(_ context.Context, h, token string) bool {
		return h == browser.Host && token == "verified"
	}}
	setBot := func(mode string) {
		exec("UPDATE machine_ingress SET bot_protection=?,revision=revision+1 WHERE machine_id=?", mode, op.MachineID)
	}
	setBot("on")
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusServiceUnavailable)
	setBot("sleep_only")
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusOK)
	exec("UPDATE runtime_bindings SET observed_state='paused',power_state='standby' WHERE id=?", op.BindingID)
	runtime.observation.State = rt.StatePaused
	observations := 0
	runtime.observe = func() { observations++ }
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusServiceUnavailable)
	if observations != 0 {
		t.Fatal("unverified request reached the runtime")
	}
	form := httptest.NewRequest(http.MethodPost, url+botPath, strings.NewReader("cf-turnstile-response=verified"))
	form.Header.Set("Origin", url)
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cookie := request(form, http.StatusSeeOther).Result().Cookies()[0]
	verified := httptest.NewRequest(http.MethodGet, url+"/", nil)
	verified.AddCookie(cookie)
	runtime.observe = func() {
		observations++
		exec("UPDATE runtime_bindings SET observed_state='running',power_state='running' WHERE id=?", op.BindingID)
		runtime.observation.State = rt.StateRunning
		runtime.observe = nil
	}
	request(verified, http.StatusOK)
	if observations == 0 {
		t.Fatal("verified request did not reach runtime access")
	}
	setBot("off")
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusOK)

	// Revoke after access observes a paused Guest. The gateway must recheck the
	// ingress revision before queuing the wake or attempting the upstream.
	exec("UPDATE runtime_bindings SET observed_state='paused',power_state='standby' WHERE id=?", op.BindingID)
	runtime.observation.State = rt.StatePaused
	runtime.observe = func() {
		runtime.observe = nil
		exec("UPDATE machine_ingress SET https_public=0,revision=revision+1 WHERE machine_id=?", op.MachineID)
	}
	request(httptest.NewRequest(http.MethodGet, url+"/", nil), http.StatusConflict)
	var wakes int
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM operations WHERE machine_id=? AND kind='wake'", op.MachineID).Scan(&wakes); err != nil || wakes != 0 {
		t.Fatalf("wake operations after revoke: %d, %v", wakes, err)
	}
}

type fixtureCNAME map[string]string

func (dns fixtureCNAME) LookupCNAME(_ context.Context, host string) (string, error) {
	if answer := dns[host]; answer != "" {
		return answer, nil
	}
	return "", errors.New("fixture DNS record is missing")
}

func TestIngressDomainDNSLocalCertificateRenewAndUnbind(t *testing.T) {
	ctx := context.Background()
	s, mid, exec := testIngressServer(t)
	s.Config.Gateway.Domains.Mode = "local_ca"
	now := time.Now()
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	intKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	issuer := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, MaxPathLenZero: true,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{"vanity.example.test"}}
	intDER, err := x509.CreateCertificate(rand.Reader, issuer, root, &intKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err = x509.ParseCertificate(intDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})) {
		t.Fatal("invalid root")
	}
	intermediates := x509.NewCertPool()
	intermediates.AddCert(issuer)
	s.ingress.domainIssuer = &localDomainCA{tls.Certificate{Certificate: [][]byte{intDER}, PrivateKey: intKey, Leaf: issuer}, roots, intermediates}
	const host = "app.vanity.example.test"
	owner, err := s.Auth.Bootstrap(ctx, "owner", "domain-test-password")
	if err != nil {
		t.Fatal(err)
	}
	ownOrganizationTestMachines(t, s, owner, mid)
	token := issueScopedToken(t, s, s.DB, owner, "domain management", owner.Scope)
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	domainPath := s.Config.API.PublicOrigin + "/v1/machines/" + mid + "/ingress/domains/" + host
	call := func(method, path, body string) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Control-Epoch", control.ControlEpoch)
		req.Header.Set("Idempotency-Key", "confirm-proxy-subdomains")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	if raw := call("GET", domainPath+"/plan?proxy_subdomains=true", ""); !strings.Contains(string(raw), "*."+host) {
		t.Fatalf("DNS plan omitted wildcard: %s", raw)
	}
	call("PUT", domainPath, `{"confirm":true,"proxy_subdomains":true}`)
	d, err := s.domainByHost(ctx, host)
	if err != nil || !d.ProxySubdomains || d.State != "pending_dns" {
		t.Fatal(d, err)
	}
	dns := fixtureCNAME{}
	s.reconcileDomain(ctx, dns, d, now)
	pending, err := s.domainByHost(ctx, d.Host)
	if err != nil || pending.State != "pending_dns" || pending.ErrorStage != "dns" {
		t.Fatal(pending, err)
	}
	for _, record := range s.domainDNSRecords("app.apps.example.test", d.Host, true) {
		if !strings.HasPrefix(record.Name, "*.") {
			dns[record.Name+"."] = record.Value
		}
	}
	s.reconcileDomain(ctx, dns, pending, now)
	if _, ok := s.activeDomain(ctx, d.Host); ok {
		t.Fatal("activated without delegated proxy DNS")
	}
	target := "app.apps.example.test."
	dns[domainWildcardProbe(d)+"."] = target
	s.reconcileDomain(ctx, dns, pending, now)
	active, ok := s.activeDomain(ctx, d.Host)
	if !ok || active.RenewalStatus != "scheduled" || active.ExpiresAt <= now.UnixMilli() {
		t.Fatal(active)
	}
	stored, _ := s.ingress.certificates.Load(d.Host)
	cert := stored.(liveDomainCertificate)
	if _, err := cert.Certificate.Leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: d.Host}); err != nil {
		t.Fatal(err)
	}
	testCustomDomainProxyPorts(t, s, mid, d.Host, roots, dns, token, exec)
	old := *cert.Certificate
	oldLeaf := *old.Leaf
	oldLeaf.NotAfter = now.Add(time.Hour)
	old.Leaf = &oldLeaf
	s.ingress.certificates.Store(d.Host, liveDomainCertificate{d.ID, &old})
	s.reconcileDomain(ctx, dns, active, now)
	renewed, ok := s.activeDomain(ctx, d.Host)
	if !ok || renewed.RenewalStatus != "renewed" {
		t.Fatal(renewed)
	}
	if _, err := s.ingress.domainIssuer.certificate(ctx, "app.disallowed.example.test"); !errors.Is(err, errDomainCertificateVerification) {
		t.Fatal(err)
	}
	exec("DELETE FROM machine_domains WHERE host=?", d.Host)
	if _, ok := s.activeDomain(ctx, d.Host); ok {
		t.Fatal("unbound domain still active")
	}
}

func testCustomDomainProxyPorts(t *testing.T, s *Server, mid, parent string, roots *x509.CertPool, dns fixtureCNAME, token string, exec func(string, ...any)) {
	t.Helper()
	exec(`INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,power_state)
		VALUES('domain_binding',?,1,'domain','current','domain','test','running');
		UPDATE machines SET current_binding_id='domain_binding',desired_power='running',binding_generation=1 WHERE id=?`, mid, mid)
	runtime := &defaultHTTPSTestRuntime{observation: rt.Observation{
		State: rt.StateRunning, Labels: map[string]string{"platform.binding": "domain_binding"},
		Identity: &rt.Identity{PID: json.RawMessage("30"), StartTime: json.RawMessage("1")},
	}}
	s.Engine = lifecycle.New(s.DB, rt.NewResolver(runtime, nil), s.Config)
	for n, name := range []string{"web", "api"} {
		guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("platform token reached Guest port")
			}
			_, _ = io.WriteString(w, name+" service")
		}))
		t.Cleanup(guest.Close)
		guestPort, local := 8000+n, guest.Listener.Addr().(*net.TCPAddr).Port
		exec(`INSERT INTO services(id,machine_id,name,revision,kind,guest_port,public_host,readiness_json,access_json,enabled)
			VALUES(?,?,?,1,'http',?,?,'{}','{}',1);
			INSERT INTO port_allocations(id,binding_id,service_id,protocol,host_port,guest_port,state)
			VALUES(?,'domain_binding',?,'tcp',?,?,'bound')`,
			name, mid, name, guestPort, name+".app."+s.Config.Gateway.AppsDomain, name, name, local, guestPort)
		runtime.observation.Ports = append(runtime.observation.Ports, rt.Port{Guest: uint16(guestPort), Host: uint16(local), Protocol: "tcp"})
	}
	subdomain := "api." + parent
	edge := httptest.NewUnstartedServer(s)
	edge.TLS = &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if proxy, binding, ok := s.customProxyForHost(hello.Context(), hello.ServerName); ok {
			return s.customProxyCertificate(hello, proxy, binding, nil, dns)
		}
		if _, ok := s.activeDomain(hello.Context(), hello.ServerName); ok {
			cert, _ := s.ingress.certificates.Load(hello.ServerName)
			return cert.(liveDomainCertificate).Certificate, nil
		}
		return nil, errors.New("no verified domain")
	}}
	edge.StartTLS()
	defer edge.Close()
	var dialer net.Dialer
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, edge.Listener.Addr().String())
		}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	get := func(host, bearer string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		return client.Do(req)
	}
	if response, err := get(subdomain, token); err == nil {
		response.Body.Close()
		t.Fatal("served proxy subdomain without its DNS proof")
	}
	dns[subdomain+"."] = "app.apps.example.test."
	for host, expected := range map[string]string{parent: "web service", subdomain: "api service"} {
		response, err := get(host, token)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || string(body) != expected {
			t.Fatalf("TLS request to %s: %d %s (%v)", host, response.StatusCode, body, err)
		}
	}
	response, err := get(subdomain, "")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous custom proxy returned %d", response.StatusCode)
	}
}

func TestIngressBotCookieScopeAndMissingVerifier(t *testing.T) {
	s, mid, _ := testIngressServer(t)
	host := "app.apps.example.test"
	v := defaultIngressSettings()
	v.BotProtection = "on"
	req := httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil)
	rec := httptest.NewRecorder()
	if !s.botChallenge(rec, req, mid, v) || rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
	s.ingress.botVerifier = &botVerifier{"site", "secret", func(_ context.Context, h, token string) bool {
		return h == host && token == "verification"
	}}
	v.BotProtection = "sleep_only"
	rec = httptest.NewRecorder()
	if !s.botChallenge(rec, req, mid, v) || rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
	if policy := rec.Header().Get("Referrer-Policy"); policy != "same-origin" {
		t.Fatalf("a browser cannot send its same-origin form Origin with this referrer policy: %q", policy)
	}
	origin := "https://" + host + ":8443"
	newForm := func(submittedOrigin string) *http.Request {
		form := httptest.NewRequest(http.MethodPost, origin+botPath, strings.NewReader("cf-turnstile-response=verification&next=%2Fexample"))
		form.Header.Set("Origin", submittedOrigin)
		form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return form
	}
	for _, invalid := range []string{"null", "https://" + host, "https://other.example.test:8443"} {
		refused := httptest.NewRecorder()
		if !s.botChallenge(refused, newForm(invalid), mid, v) || refused.Code != http.StatusForbidden {
			t.Fatalf("accepted Origin %q with status %d", invalid, refused.Code)
		}
	}
	form := newForm(origin)
	rec = httptest.NewRecorder()
	if !s.botChallenge(rec, form, mid, v) || rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/example" {
		t.Fatal(rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	if cookie.MaxAge != 86400 || !cookie.HttpOnly || !cookie.Secure || cookie.Domain != "" {
		t.Fatal(cookie)
	}
	req.AddCookie(cookie)
	if s.botChallenge(httptest.NewRecorder(), req, mid, v) {
		t.Fatal("valid browser remained blocked")
	}
	if s.ingress.botVerifier.passed(req, "a."+host, v.Revision) {
		t.Fatal("browser cookie reusable on another origin")
	}
	gateway.StripRequest(req)
	if _, err := req.Cookie(botCookie); err != http.ErrNoCookie {
		t.Fatal("browser cookie forwarded")
	}
	v.BotProtection = "off"
	if s.botChallenge(httptest.NewRecorder(), req, mid, v) {
		t.Fatal("off mode blocked a request")
	}
}

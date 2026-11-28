package platformapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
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
	d := domainBinding{ID: "for-test", MachineID: mid, Host: "app.vanity.example.test", State: "pending_dns", Revision: 1}
	exec("INSERT INTO machine_domains(host,machine_id,revision,domain_id,state) VALUES(?,?,?,?,?)", d.Host, mid, d.Revision, d.ID, d.State)
	dns := fixtureCNAME{}
	s.reconcileDomain(ctx, dns, d, now)
	pending, err := s.domainByHost(ctx, d.Host)
	if err != nil || pending.State != "pending_dns" || pending.ErrorStage != "dns" {
		t.Fatal(pending, err)
	}
	for _, record := range s.domainDNSRecords(mid, d.Host) {
		dns[record.Name+"."] = record.Value
	}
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

func TestIngressBotCookieScopeAndMissingVerifier(t *testing.T) {
	s, mid, _ := testIngressServer(t)
	host := machineWebHost(mid, s.Config.Gateway.AppsDomain)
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
	form := httptest.NewRequest(http.MethodPost, "https://"+host+botPath, strings.NewReader("cf-turnstile-response=verification&next=%2Fexample"))
	form.Header.Set("Origin", "https://"+host)
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

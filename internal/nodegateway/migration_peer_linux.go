package nodegateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

type migrationGrant struct {
	Step   [32]byte            `json:"step"`
	Source nodeproto.Authority `json:"source"`
	Pin    string              `json:"pin"`
	Round  uint32              `json:"round"`
	Until  int64               `json:"until"`
}

func migrationStepDigest(step nodeproto.MigrationStep) [32]byte {
	raw, _ := json.Marshal(step)
	return sha256.Sum256(raw)
}

func (s *Server) issueMigrationPermit(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationPermitRequest) (nodeproto.MigrationAdmission[rt.MigrationReceipt], error) {
	var out nodeproto.MigrationAdmission[rt.MigrationReceipt]
	if err := s.migrationScope(scope, route, in.Step); err != nil {
		return out, err
	}
	step := in.Step.Request
	validStep := in.Round == 0 && (step.Step == rt.MigrationPrepareTarget || step.Step == rt.MigrationPrewarmTarget)
	if in.Round > 0 {
		validStep = step.Step == rt.MigrationPreflightTarget && step.Ticket.Mode == rt.MigrationLive
	}
	if !validStep || step.Decision != nil || !in.Source.Valid() || in.Source.WorkerID != step.Ticket.Source.WorkerID ||
		in.Source.ControllerID != s.authority.ControllerID || in.Source.ControlEpoch != s.authority.ControlEpoch ||
		!nodeproto.ValidDigest(in.SourcePin) || s.migrationTLS.Leaf == nil {
		return out, rt.ErrInvalid
	}
	if in.Round == 0 {
		if step.Step == rt.MigrationPrewarmTarget {
			if _, err := migrationTemplateRoot(route, step); err != nil {
				return out, err
			}
		}
		result, err := workerResult(runMigration(ctx, route, in.Step, nil, nil))
		if err != nil || result.Fault == nil || result.Fault.Code != "E_MIGRATION_TRANSFER_REQUIRED" {
			out.WorkerResult = result
			return out, err
		}
		if step.Step == rt.MigrationPrepareTarget && step.Ticket.Mode == rt.MigrationLive {
			probe, cancel := context.WithTimeout(ctx, time.Second)
			chunks, _ := route.Worker.QueryMigrationPrecopy(probe, step.Ticket.ID)
			cancel()
			var roots []string
			if len(route.RootGenerations) <= nodeproto.MigrationRootLimit {
				roots = slices.Sorted(maps.Keys(route.RootGenerations))
			}
			if len(roots) > 0 || len(chunks) > 0 {
				out.Reuse = &nodeproto.MigrationReuseOffer{Session: s.session, Roots: roots, PrecopyChunks: chunks}
			}
		}
	}
	grant := migrationGrant{migrationStepDigest(in.Step), in.Source, in.SourcePin, in.Round, time.Now().Add(90 * time.Second).Unix()}
	raw, _ := json.Marshal(grant)
	mac := hmac.New(sha256.New, s.migrationKey[:])
	mac.Write(raw)
	out.Permit = &nodeproto.MigrationPermit{
		Authorization: base64.RawURLEncoding.EncodeToString(append(raw, mac.Sum(nil)...)),
		Certificate:   s.migrationTLS.Leaf.Raw,
		Session:       s.session,
		Socket:        s.migrationSocket,
	}
	return out, nil
}

func (s *Server) migrationPeer(r *http.Request) (migrationGrant, time.Time, error) {
	var grant migrationGrant
	var zero time.Time
	denied := &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.VerifiedChains) != 0 {
		return grant, zero, denied
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Migration ")
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if !ok || err != nil || len(raw) <= sha256.Size || len(raw) > 2048 {
		return grant, zero, denied
	}
	body, signature := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	mac := hmac.New(sha256.New, s.migrationKey[:])
	mac.Write(body)
	peer := r.TLS.PeerCertificates[0]
	if !hmac.Equal(mac.Sum(nil), signature) || decodeJSON(bytes.NewReader(body), &grant) != nil ||
		grant.Until <= time.Now().Unix() ||
		nodeproto.VerifyPeer(peer, grant.Pin, nodeproto.WorkerURI(grant.Source)) != nil {
		return grant, zero, denied
	}
	return grant, peer.NotAfter, nil
}

func migrationPeerClient(in nodeproto.MigrationSend, signer tls.Certificate) (*http.Client, error) {
	origin, err := url.Parse(in.Origin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return nil, rt.ErrInvalid
	}
	cert, err := x509.ParseCertificate(in.Permit.Certificate)
	if err != nil || nodeproto.VerifyPeer(cert, in.TargetPin, nodeproto.WorkerURI(in.Target)) != nil {
		return nil, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dial := dialer.DialContext
	if in.Socket != "" {
		if in.Socket != "@smolvm-migration-"+in.Permit.Session {
			return nil, rt.ErrInvalid
		}
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", in.Socket)
		}
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: dial, DisableKeepAlives: true, TLSHandshakeTimeout: 5 * time.Second,
			DisableCompression: true, MaxResponseHeaderBytes: 32 << 10,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, ServerName: in.ServerName,
				RootCAs: roots, Certificates: []tls.Certificate{signer},
				NextProtos: []string{nodeproto.MigrationPeerALPN, "http/1.1"}},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func sendMigrationData[In any](ctx context.Context, client *http.Client, plan nodeproto.MigrationSend,
	path string, header In, body io.Reader) (json.RawMessage, error) {
	raw, err := json.Marshal(header)
	if err != nil || len(raw) > nodeproto.MigrationHeaderLimit {
		return nil, rt.ErrInvalid
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(raw)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, plan.Origin+path,
		io.MultiReader(bytes.NewReader(frame), bytes.NewReader(raw), body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Migration "+plan.Permit.Authorization)
	req.Header.Set("Content-Type", "application/octet-stream")
	response, err := client.Do(req)
	if err != nil {
		return nil, &nodeproto.Failure{Code: nodeproto.CodeUnknown}
	}
	defer response.Body.Close()
	raw, err = io.ReadAll(io.LimitReader(response.Body, nodeproto.ControlReplyLimit+1))
	if err != nil || len(raw) > nodeproto.ControlReplyLimit || !json.Valid(raw) {
		return nil, &nodeproto.Failure{Code: nodeproto.CodeUnknown}
	}
	if response.StatusCode != http.StatusOK {
		var failure nodeproto.Failure
		if err := decodeJSON(bytes.NewReader(raw), &failure); err != nil || failure.Code == "" {
			return nil, &nodeproto.Failure{Code: nodeproto.CodeUnknown}
		}
		return nil, &failure
	}
	return raw, nil
}

package platformapi

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/hostbound"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func hostBoundTrustRequired() error {
	return &lifecycle.Failure{Code: "HOST_BOUND_GUEST_TRUST_REQUIRED", Message: "enable the destination-scoped CA for the current Guest execution"}
}

type hostBoundCA struct {
	pem    string
	digest string
}

type hostBoundTrust struct {
	digest          string
	domains         []string
	workerConfirmed bool
}

func (s *Server) readHostBoundTrust(ctx context.Context, b registry.Binding) (hostBoundTrust, error) {
	var trust hostBoundTrust
	var domains sql.NullString
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT ca_digest,approved_domains_json,worker_confirmed FROM machine_host_bound_trust
		WHERE machine_id=? AND binding_id=? AND incarnation_id=? AND execution_epoch=?`,
		b.MachineID, b.ID, b.IncarnationID, b.ExecutionEpoch).Scan(&trust.digest, &domains, &trust.workerConfirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return hostBoundTrust{}, nil
	}
	if err == nil && domains.Valid {
		err = json.Unmarshal([]byte(domains.String), &trust.domains)
	}
	return trust, err
}

func hostBoundDomains(refs []environment.HostBoundReference) []string {
	var domains []string
	for _, ref := range refs {
		domains = append(domains, ref.Domains...)
	}
	slices.Sort(domains)
	return slices.Compact(domains)
}

func (trust hostBoundTrust) allows(domains []string) bool {
	if trust.digest == "" || len(trust.domains) == 0 {
		return false
	}
	for _, domain := range domains {
		if !slices.Contains(trust.domains, domain) {
			return false
		}
	}
	return true
}

func (s *Server) applyHostBoundEnvironment(ctx context.Context, b registry.Binding, revision environment.Revision, refs []environment.HostBoundReference, phase, trustedCA string) (hostBoundCA, error) {
	if err := s.currentIngressBinding(ctx, b); err != nil {
		return hostBoundCA{}, err
	}
	adapter, err := s.ForBinding(b)
	if err != nil {
		return hostBoundCA{}, err
	}
	worker := workerclient.HostBoundForAdapter(adapter, b.RuntimeBundleID)
	if worker == nil {
		return hostBoundCA{}, environmentError(environment.ErrHostBoundTransport)
	}
	in := workerclient.HostBoundDeliveryRequest{
		Expected: lifecycle.WorkerExecution(b), CatalogRevision: revision.Catalog, MachineRevision: revision.Machine,
		Bindings: make([]hostbound.Binding, 0, len(refs)), Phase: phase, TrustedCA: trustedCA,
	}
	defer func() {
		for _, binding := range in.Bindings {
			clear(binding.Value)
		}
	}()
	for _, ref := range refs {
		value, err := s.environmentStore().Secrets.Open(ref.Ref)
		if err != nil {
			return hostBoundCA{}, environmentError(environment.ErrUnavailable)
		}
		in.Bindings = append(in.Bindings, hostbound.Binding{
			Ref: ref.Ref.SecretRef, Version: ref.Ref.Version, Placeholder: ref.Placeholder,
			Domains: ref.Domains, Parts: ref.ReplaceIn, Value: value,
		})
	}
	receipt, err := worker.ApplyHostBoundDelivery(ctx, in)
	if err != nil {
		return hostBoundCA{}, &lifecycle.Failure{Code: "HOST_BOUND_WORKER_UNAVAILABLE", Message: "the current Worker did not apply the destination-scoped TLS policy"}
	}
	if !workerclient.VerifyHostBoundReceipt(in, receipt) {
		return hostBoundCA{}, rt.ErrUncertain
	}
	if err := s.currentIngressBinding(ctx, b); err != nil {
		return hostBoundCA{}, err
	}
	if len(in.Bindings) == 0 {
		return hostBoundCA{}, nil
	}
	if receipt.ExpiresAt != nil && !receipt.ExpiresAt.After(time.Now()) {
		return hostBoundCA{}, rt.ErrUncertain
	}
	return validateHostBoundCA(receipt.CAPEM, hostBoundDomains(refs))
}

func validateHostBoundCA(certificate string, domains []string) (hostBoundCA, error) {
	raw, trailing := pem.Decode([]byte(certificate))
	if raw == nil || raw.Type != "CERTIFICATE" || strings.TrimSpace(string(trailing)) != "" {
		return hostBoundCA{}, &lifecycle.Failure{Code: "HOST_BOUND_CA_INVALID", Message: "the Worker returned an invalid TLS CA"}
	}
	cert, err := x509.ParseCertificate(raw.Bytes)
	now := time.Now()
	if err != nil || !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 || !cert.PermittedDNSDomainsCritical ||
		!slices.Equal(cert.PermittedDNSDomains, hostbound.DNSConstraints(domains)) || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return hostBoundCA{}, &lifecycle.Failure{Code: "HOST_BOUND_CA_INVALID", Message: "the Worker CA is expired or its DNS name constraints do not match the configured destinations"}
	}
	checksum := sha256.Sum256(cert.Raw)
	return hostBoundCA{certificate, hex.EncodeToString(checksum[:])}, nil
}

const guestInstallHostBoundCA = `
command -v update-ca-certificates >/dev/null
command -v openssl >/dev/null
dir=/usr/local/share/ca-certificates
test -d "$dir"
test ! -L "$dir"
tmp=$(mktemp "$dir/.smolvm-host-bound.XXXXXX")
trap 'test ! -e "$tmp" || unlink "$tmp"' EXIT
cat >"$tmp"
chmod 0644 "$tmp"
target="$dir/smolvm-host-bound-$1.crt"
mv -fT "$tmp" "$target"
update-ca-certificates >/dev/null
openssl verify -CAfile /etc/ssl/certs/ca-certificates.crt "$target" >/dev/null
`

const guestPruneHostBoundCAs = `
dir=/usr/local/share/ca-certificates
test -d "$dir"
test ! -L "$dir"
keep="$dir/smolvm-host-bound-$1.crt"
pending="$dir/.smolvm-host-bound-refresh"
for item in "$dir"/smolvm-host-bound-*.crt "$dir"/smolvm-host-bound.crt; do
    if [ -f "$item" ] && [ "$item" != "$keep" ]; then
        : >"$pending"
        unlink "$item"
    fi
done
if [ -f "$pending" ]; then
    update-ca-certificates --fresh >/dev/null
    unlink "$pending"
fi
`

func (s *Server) updateGuestHostBoundCA(ctx context.Context, b registry.Binding, command, digest, certificate string) error {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return environmentError(environment.ErrHostBoundTransport)
	}
	result, err := guest.GuestExec(ctx, b.ExecutionRef(), rt.ExecRequest{
		Command: []string{"/bin/sh", "-ceu", command, "host-bound-ca", digest}, Stdin: certificate, TimeoutSeconds: 30,
	})
	if err != nil || result.ExitCode != 0 {
		return &lifecycle.Failure{Code: "HOST_BOUND_GUEST_TRUST_FAILED", Message: "the Guest could not update the destination-scoped CA in its system trust store"}
	}
	return nil
}

func (s *Server) recordGuestHostBoundCA(ctx context.Context, b registry.Binding, ca hostBoundCA, domains []string) error {
	approved, err := json.Marshal(domains)
	if err != nil {
		return err
	}
	result, err := s.DB.DB().ExecContext(ctx, `INSERT INTO machine_host_bound_trust
		(machine_id,binding_id,incarnation_id,execution_epoch,ca_digest,approved_domains_json,worker_confirmed)
		SELECT m.id,b.id,b.incarnation_id,b.execution_epoch,?,?,0 FROM machines m
		JOIN runtime_bindings b ON b.id=m.current_binding_id
		WHERE m.id=? AND m.deleted_at IS NULL AND b.id=? AND b.incarnation_id=? AND b.execution_epoch=?
		ON CONFLICT(machine_id) DO UPDATE SET binding_id=excluded.binding_id,incarnation_id=excluded.incarnation_id,
		execution_epoch=excluded.execution_epoch,ca_digest=excluded.ca_digest,approved_domains_json=excluded.approved_domains_json,
		worker_confirmed=0`, ca.digest, string(approved), b.MachineID, b.ID, b.IncarnationID, b.ExecutionEpoch)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		return registry.ErrGeneration
	}
	return nil
}

// Prepare does not touch the Worker data plane. Keep the previous trust root
// until the Guest installs the proposed root and the Worker acknowledges it.
func (s *Server) reconcileHostBoundEnvironment(ctx context.Context, b registry.Binding, rev environment.Revision,
	refs []environment.HostBoundReference, approve, prune bool) (hostBoundCA, error) {
	hash := sha256.Sum256([]byte(b.MachineID))
	lock := &s.hostBoundLocks[int(hash[0])%len(s.hostBoundLocks)]
	lock.Lock()
	defer lock.Unlock()

	trust, err := s.readHostBoundTrust(ctx, b)
	if err != nil {
		return hostBoundCA{}, err
	}
	current, _, err := s.environmentStore().HostBoundPlan(ctx, b.MachineID)
	if err != nil {
		return hostBoundCA{}, err
	}
	if current != rev {
		return hostBoundCA{}, registry.ErrRevision
	}

	domains := hostBoundDomains(refs)
	if len(domains) == 0 || !approve && !trust.allows(domains) {
		if trust.digest != "" {
			if _, err := s.applyHostBoundEnvironment(ctx, b, rev, nil, workerclient.HostBoundCommit, ""); err != nil {
				return hostBoundCA{}, err
			}
		}
		if len(domains) != 0 {
			return hostBoundCA{}, hostBoundTrustRequired()
		}
		if trust.digest != "" {
			if err := s.updateGuestHostBoundCA(ctx, b, guestPruneHostBoundCAs, "", ""); err != nil {
				return hostBoundCA{}, err
			}
			_, err = s.DB.DB().ExecContext(ctx, `DELETE FROM machine_host_bound_trust WHERE machine_id=?
				AND binding_id=? AND incarnation_id=? AND execution_epoch=? AND ca_digest=?`,
				b.MachineID, b.ID, b.IncarnationID, b.ExecutionEpoch, trust.digest)
		}
		return hostBoundCA{}, err
	}

	proposed, err := s.applyHostBoundEnvironment(ctx, b, rev, refs, workerclient.HostBoundPrepare, "")
	if err != nil {
		return hostBoundCA{}, err
	}
	replace := approve || trust.digest != proposed.digest || !slices.Equal(trust.domains, domains)
	if replace {
		if err := s.updateGuestHostBoundCA(ctx, b, guestInstallHostBoundCA, proposed.digest, proposed.pem); err != nil {
			return hostBoundCA{}, err
		}
	}
	current, _, err = s.environmentStore().HostBoundPlan(ctx, b.MachineID)
	if err != nil {
		return hostBoundCA{}, err
	}
	if current != rev {
		return hostBoundCA{}, registry.ErrRevision
	}
	if replace {
		// Record the Guest's verified trust before publication so a lost
		// Worker receipt leaves a durable, retryable approval.
		if err := s.recordGuestHostBoundCA(ctx, b, proposed, domains); err != nil {
			return hostBoundCA{}, err
		}
	}
	ca, err := s.applyHostBoundEnvironment(ctx, b, rev, refs, workerclient.HostBoundCommit, proposed.digest)
	if err != nil {
		return hostBoundCA{}, err
	}
	if replace || !trust.workerConfirmed {
		result, err := s.DB.DB().ExecContext(ctx, `UPDATE machine_host_bound_trust SET worker_confirmed=1
			WHERE machine_id=? AND binding_id=? AND incarnation_id=? AND execution_epoch=? AND ca_digest=?`,
			b.MachineID, b.ID, b.IncarnationID, b.ExecutionEpoch, ca.digest)
		if err != nil {
			return hostBoundCA{}, err
		}
		if rows, err := result.RowsAffected(); err != nil || rows != 1 {
			return hostBoundCA{}, registry.ErrGeneration
		}
	}
	if replace || prune {
		if err := s.updateGuestHostBoundCA(ctx, b, guestPruneHostBoundCAs, ca.digest, ""); err != nil {
			slog.Warn("host-bound Guest trust cleanup pending", "machine", b.MachineID, "error", err)
		}
	}
	return ca, nil
}

func (s *Server) hostBoundEnvironmentRoutes() {
	const path = "/v1/machines/{machine}/environment/host-bound-trust"
	s.route("POST "+path, s.installHostBoundCA)
	s.route("GET "+path, s.getHostBoundTrust)
}

func (s *Server) getHostBoundTrust(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, id); err != nil {
		return err
	}
	ctx := r.Context()
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return err
	}
	if m.DeletedAt != nil {
		return registry.ErrNotFound
	}
	result, err := s.hostBoundTrustStatus(ctx, m)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, result)
}

func (s *Server) installHostBoundCA(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return err
	}
	if err := p.Authorize(auth.ActionRead, r.PathValue("machine")); err != nil {
		return err
	}
	var input struct {
		InstallCA      bool  `json:"install_ca"`
		ExecutionEpoch int64 `json:"expected_execution_epoch"`
	}
	if err := decode(r, &input); err != nil || !input.InstallCA || input.ExecutionEpoch < 1 {
		return registry.ErrInvalid
	}
	ctx, id := r.Context(), r.PathValue("machine")
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return err
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	if m.Revision != expected {
		return registry.ErrRevision
	}
	if m.CurrentBinding == nil || m.CurrentBinding.ExecutionEpoch != input.ExecutionEpoch {
		return registry.ErrGeneration
	}
	b := *m.CurrentBinding
	if err := s.currentIngressBinding(ctx, b); err != nil {
		return err
	}
	rev, plan, err := s.environmentStore().HostBoundPlan(ctx, id)
	if err != nil {
		return environmentError(err)
	}
	if len(plan) == 0 {
		return &lifecycle.Failure{Code: "HOST_BOUND_CONFIGURATION_REQUIRED", Message: "configure a host-bound Secret for this machine first"}
	}
	_, err = s.applyAccessMutation(r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		var current bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines
			WHERE id=? AND revision=? AND current_binding_id=? AND deleted_at IS NULL)`, id, expected, b.ID).Scan(&current)
		if err == nil && !current {
			err = registry.ErrGeneration
		}
		return registry.MutationResult{Response: lifecycle.JSON(input)}, err
	})
	if err != nil {
		return err
	}
	ca, err := s.reconcileHostBoundEnvironment(ctx, b, rev, plan, true, false)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]any{"status": "installed", "execution_epoch": b.ExecutionEpoch, "ca_sha256": ca.digest})
}

func (s *Server) writeHostBoundEnvironmentMutation(w http.ResponseWriter, r *http.Request, raw json.RawMessage, organization, machine string) error {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	attempted, syncErr := s.refreshHostBoundTrust(ctx, organization, machine)
	if !attempted && syncErr == nil {
		return write(w, http.StatusOK, raw)
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		return err
	}
	response["host_bound_delivery"] = "applied"
	if syncErr != nil {
		response["host_bound_delivery"] = "pending"
		response["host_bound_delivery_error"] = "HOST_BOUND_RECONCILIATION_REQUIRED"
	}
	return write(w, http.StatusOK, response)
}

func (s *Server) refreshHostBoundTrust(ctx context.Context, organization, machine string) (bool, error) {
	available, err := environment.HostBoundSchemaAvailable(ctx, s.DB.ReadDB())
	if err != nil || !available {
		return false, err
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT m.id FROM machine_host_bound_trust h
		JOIN machines m ON m.id=h.machine_id JOIN runtime_bindings b ON b.id=m.current_binding_id
		JOIN machine_ownership o ON o.machine_id=m.id
		WHERE m.deleted_at IS NULL AND h.binding_id=b.id AND h.incarnation_id=b.incarnation_id
		  AND h.execution_epoch=b.execution_epoch AND b.power_state='running' AND (?='' OR m.id=?)
		  AND (?='' OR o.organization_id=?)
		ORDER BY m.id`, machine, machine, organization, organization)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	var syncErr error
	for _, id := range ids {
		syncErr = errors.Join(syncErr, s.refreshMachineHostBoundTrust(ctx, id))
	}
	return len(ids) != 0, syncErr
}

func (s *Server) refreshMachineHostBoundTrust(ctx context.Context, id string) error {
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil || m.CurrentBinding == nil {
		return err
	}
	b := *m.CurrentBinding
	rev, refs, err := s.environmentStore().HostBoundPlan(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.reconcileHostBoundEnvironment(ctx, b, rev, refs, false, true)
	return err
}

func (s *Server) renewHostBoundTrust(ctx context.Context) {
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for {
		request, cancel := context.WithTimeout(ctx, time.Minute)
		_, err := s.refreshHostBoundTrust(request, "", "")
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("host-bound delivery reconciliation", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

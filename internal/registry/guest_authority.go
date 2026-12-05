package registry

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrGuestAuthorityRevoked = errors.New("Guest operation authority is no longer current")

// A named private network is local to its Worker runtime. Both sides can
// use the default network pool, or occupy the same named private network.
const guestDataNetwork = `
	SELECT 1 FROM machines target
	LEFT JOIN runtime_bindings target_binding ON target_binding.id=target.current_binding_id
	LEFT JOIN runtime_bindings source_binding ON source_binding.id=m.current_binding_id
	WHERE target.id=`

const matchingGuestDataNetwork = ` AND target.deleted_at IS NULL AND (
	m.id=target.id OR (
		COALESCE(json_extract(m.spec_json,'$.network.network_id'),'')=
			COALESCE(json_extract(target.spec_json,'$.network.network_id'),'')
		AND (COALESCE(json_extract(m.spec_json,'$.network.network_id'),'')='' OR (
			m.worker_id=target.worker_id AND source_binding.runtime_instance_id=target_binding.runtime_instance_id))
		AND (` + matchingMachineNetworkMembership + `)))
`

func (s *Store) GuestDataNetworkAllowed(ctx context.Context, source, target string) (bool, error) {
	return guestDataNetworkAllowed(ctx, s.reader, source, target)
}

func GuestDataNetworkAllowedTx(ctx context.Context, tx *sql.Tx, source, target string) (bool, error) {
	return guestDataNetworkAllowed(ctx, tx, source, target)
}

func guestDataNetworkAllowed(ctx context.Context, db queryer, source, target string) (bool, error) {
	var allowed bool
	err := db.QueryRowContext(ctx, "SELECT "+guestDataNetworkSQL("?1", "?2"),
		source, target).Scan(&allowed)
	return allowed, err
}

func guestDataNetworkSQL(source, target string) string {
	return `EXISTS (SELECT 1 FROM machines m WHERE m.id=` + source + `
		AND m.deleted_at IS NULL AND EXISTS(` + guestDataNetwork + target + matchingGuestDataNetwork + `))`
}

// Default Guest create permissions remain on the source's approved runtime
// and underlying network. A pending or active isolation policy blocks them.
const managedGuestCreateRoute = `g.managed_access=0 OR (
	json_extract(g.limits_json,'$.create.runtime_instance_id')=b.runtime_instance_id
	AND COALESCE(json_extract(g.limits_json,'$.create.network_id'),'')=COALESCE(json_extract(m.spec_json,'$.network.network_id'),'')
	AND COALESCE(NULLIF(json_extract(g.limits_json,'$.create.network_mode'),''),'native')=
		COALESCE(NULLIF(json_extract(m.spec_json,'$.network.mode'),''),'native')
	AND NOT EXISTS (SELECT 1 FROM machine_network_memberships n WHERE n.machine_id=m.id AND (
		json_array_length(n.networks_json)>0 OR n.policy_revision<>n.applied_revision OR n.applied_binding_id IS NOT b.id))
)`

func ManagedGuestCreateAllowedTx(ctx context.Context, tx *sql.Tx, source, grant string) (bool, error) {
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM guest_grants g JOIN machines m ON m.id=g.source_machine_id
		JOIN runtime_bindings b ON b.id=m.current_binding_id
		WHERE m.id=? AND g.id=? AND (`+managedGuestCreateRoute+`))`, source, grant).Scan(&allowed)
	return allowed, err
}

// CheckGuestDispatch revalidates the exact credential recorded at acceptance.
// Owner and internal operations use the existing authorization path.
func (s *Store) CheckGuestDispatch(ctx context.Context, operation string) error {
	var authorized bool
	now := time.Now().UnixMilli()
	const target = "CASE o.kind WHEN 'fork' THEN o.source_machine_id ELSE o.machine_id END"
	err := s.reader.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM guest_credentials c JOIN guest_grants g ON g.id=c.grant_id
		JOIN guest_identities i ON i.machine_id=g.source_machine_id
		JOIN machines m ON m.id=i.machine_id JOIN principals p ON p.id=i.principal_id
		JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id
		WHERE a.credential_id=c.id AND a.grant_id=g.id AND a.grant_revision=g.revision
		AND g.revoked_at IS NULL AND g.expires_at>? AND c.expires_at>? AND p.disabled=0
		AND m.deleted_at IS NULL AND b.status='current' AND b.power_state='running' AND b.generation=m.binding_generation
		AND c.binding_id=b.id AND c.runtime_instance_id=b.runtime_instance_id AND c.runtime_bundle_id=b.runtime_bundle_id
		AND c.runtime_object_id=b.runtime_instance_object_id AND c.incarnation_id=b.incarnation_id
		AND c.execution_epoch=b.execution_epoch AND c.receipt_operation_id IS NULL
		AND (c.binding_generation=0 OR c.binding_generation=b.generation) AND (c.worker_id='' OR c.worker_id=b.worker_id AND c.worker_id=m.worker_id)
		AND (o.kind='create' AND g.action='machine.create'
			OR o.kind IN ('independent_fork','fork_batch','fork') AND g.action='machine.fork'
			OR o.kind IN ('task_start','task_cancel') AND g.action IN ('machine.task','agent.session')
			OR o.kind='task_start' AND g.action='automation.run'
			OR o.kind IN ('delete','stop') AND g.action='machine.delete')
		AND (g.action='machine.create' OR `+GuestGrantMachineTargetSQL(target)+`)
		AND (`+GuestOwnerCurrent+`)
		AND (g.action<>'machine.create' OR (`+managedGuestCreateRoute+`))
		AND (o.kind NOT IN ('task_start','task_cancel') OR `+guestDataNetworkSQL("g.source_machine_id", "o.machine_id")+`)
		AND i.principal_id=o.principal_id
	) FROM guest_operation_authority a JOIN operations o ON o.id=a.operation_id WHERE o.id=?`, now, now, operation).Scan(&authorized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !authorized {
		return ErrGuestAuthorityRevoked
	}
	return nil
}

func (s *Store) GuestOperation(ctx context.Context, operation, principal, grant string) (Operation, error) {
	return s.selectedOperation(ctx, `SELECT o.id FROM guest_operation_authority a
		JOIN operations o ON o.id=a.operation_id WHERE o.id=? AND o.principal_id=? AND a.grant_id=?`, operation, principal, grant)
}

// GuestOperationCredential identifies a Guest-authorized native Task's
// recorded credential. Other Task callers follow normal API authorization.
func (s *Store) GuestOperationCredential(ctx context.Context, operation string) (string, error) {
	var credential string
	err := s.reader.QueryRowContext(ctx, `SELECT credential_id FROM guest_operation_authority
		WHERE operation_id=?`, operation).Scan(&credential)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return credential, err
}

// GuestOwnerCurrent uses guest identity alias i. Ownership changes and
// membership revocation take effect for existing credentials and queued work.
const GuestOwnerCurrent = `EXISTS (
	SELECT 1 FROM machine_ownership own JOIN organization_members member
	  ON member.organization_id=own.organization_id AND member.principal_id=own.owner_principal_id
	JOIN principals owner ON owner.id=member.principal_id AND owner.disabled=0
	WHERE own.machine_id=i.machine_id AND own.owner_principal_id=i.owner_principal_id
) OR (
	NOT EXISTS (SELECT 1 FROM machine_ownership own WHERE own.machine_id=i.machine_id)
	AND EXISTS (SELECT 1 FROM installation_owner install JOIN principals owner ON owner.id=install.principal_id
		WHERE owner.id=i.owner_principal_id AND owner.disabled=0)
)`

// GuestGrantMachineTargetSQL uses the attested grant and Guest identity aliases
// g and i. Managed permissions follow live ownership. Explicit grants follow
// their saved scope inside the organization's machine visibility boundary.
func GuestGrantMachineTargetSQL(target string) string {
	const source = "g.source_machine_id"
	const managed = "g.managed_access=1 AND g.scope='created'"
	target = "(" + target + ")"
	return `EXISTS (SELECT 1 FROM machines guest_machine
		WHERE guest_machine.id=` + target + ` AND guest_machine.deleted_at IS NULL AND (
		(` + managed + ` AND EXISTS (
			SELECT 1 FROM machine_ownership guest_source JOIN machine_ownership guest_target
				ON guest_target.organization_id=guest_source.organization_id
			LEFT JOIN machine_specs guest_source_spec ON guest_source_spec.machine_id=guest_source.machine_id
			WHERE guest_source.machine_id=` + source + ` AND guest_target.machine_id=guest_machine.id
			AND COALESCE(json_extract(guest_source_spec.current_json,'$.isolated'),0)=0
			AND ((guest_source.visibility='private' AND guest_target.owner_principal_id=guest_source.owner_principal_id)
				OR (guest_source.visibility='shared' AND guest_target.visibility='shared')))
			AND (g.action<>'machine.fork' OR ` + guestDataNetworkSQL(source, "guest_machine.id") + `)
			AND (g.action<>'agent.session' OR guest_machine.id<>` + source + `))
		OR (NOT (` + managed + `) AND ` + guestTargetBoundarySQL(source, "guest_machine.id") + ` AND (
			(g.scope='target' AND g.target_machine_id=guest_machine.id)
			OR (g.scope IN ('self','self_and_created') AND ` + source + `=guest_machine.id)
			OR (g.scope IN ('created','self_and_created') AND EXISTS (
				SELECT 1 FROM guest_created_machines child WHERE child.machine_id=guest_machine.id
				AND child.creator_principal_id=i.principal_id AND child.owner_principal_id=i.owner_principal_id))))))`
}

// guestTargetBoundarySQL checks organization and visibility even when a
// previously issued grant named the target explicitly.
func guestTargetBoundarySQL(source, target string) string {
	return `(` + source + `=` + target + ` OR COALESCE((
		SELECT EXISTS(SELECT 1 FROM machine_ownership guest_dst
			WHERE guest_dst.machine_id=` + target + ` AND guest_dst.organization_id=guest_src.organization_id
			AND (guest_src.visibility='private' OR guest_dst.visibility='shared'))
		FROM machine_ownership guest_src WHERE guest_src.machine_id=` + source + `),
		NOT EXISTS(SELECT 1 FROM machine_ownership WHERE machine_id=` + target + `)))`
}

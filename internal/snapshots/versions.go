package snapshots

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

var snapshotNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func ValidName(name string) bool { return snapshotNamePattern.MatchString(name) }

type Version struct {
	Name          string `json:"name"`
	ID            string `json:"version"`
	Current       bool   `json:"current"`
	AliasRevision int64  `json:"alias_revision"`
	Publication   string `json:"publication"`
}

type Versions struct {
	Name      string     `json:"name"`
	CurrentID string     `json:"current_snapshot_id,omitempty"`
	Revision  int64      `json:"alias_revision"`
	Items     []Snapshot `json:"items"`
}

type Promotion struct {
	Name      string `json:"name"`
	CurrentID string `json:"current_snapshot_id"`
	Revision  int64  `json:"alias_revision"`
	Changed   bool   `json:"changed"`
}

type VersionPublication struct {
	Name     string `json:"snapshot_name"`
	Revision int64  `json:"alias_revision"`
	Status   string `json:"publication"`
}

// ReserveVersion records the revision seen when a capture is accepted. Captures
// on different machines can proceed in parallel against the same alias.
func ReserveVersion(ctx context.Context, tx *sql.Tx, operationID, organization, actor, machine, name string, staged bool, expected int64) error {
	if !ValidName(name) || expected < 0 {
		return registry.ErrInvalid
	}
	owner, err := registry.MachineOwnershipTx(ctx, tx, machine)
	if err != nil {
		return err
	}
	if owner.OrganizationID != organization || organization == "" {
		return registry.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO snapshot_names(organization_id,name) VALUES(?,?) ON CONFLICT DO NOTHING", organization, name); err != nil {
		return err
	}
	var revision int64
	var ready *string
	err = tx.QueryRowContext(ctx, `SELECT n.revision,n.ready_snapshot_id FROM snapshot_names n
		LEFT JOIN snapshot_version_saves v ON v.snapshot_id=n.ready_snapshot_id
		WHERE n.organization_id=? AND n.name=? AND (v.snapshot_id IS NULL OR v.shared=1 OR v.captured_by=?)`,
		organization, name, actor).Scan(&revision, &ready)
	if err != nil {
		return err
	}
	if expected != 0 && expected != revision {
		return registry.ErrRevision
	}
	if staged && ready == nil {
		return registry.ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO snapshot_version_saves
		(operation_id,organization_id,name,expected_alias_revision,staged,captured_by,shared)
		VALUES(?,?,?,?,?,?,?)`, operationID, organization, name, revision, staged, actor, owner.Visibility == registry.MachineShared)
	return err
}

// PublishVersion updates a ready capture and its alias in the same transaction
// that settles the save. A stale save stays addressable by its fixed ID.
func PublishVersion(ctx context.Context, tx *sql.Tx, operationID, id string) (*VersionPublication, error) {
	var out VersionPublication
	var expected int64
	var staged bool
	var organization string
	err := tx.QueryRowContext(ctx, `SELECT name,organization_id,expected_alias_revision,staged FROM snapshot_version_saves
		WHERE operation_id=? AND snapshot_id IS NULL`, operationID).Scan(&out.Name, &organization, &expected, &staged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.Status = "staged"
	if !staged {
		result, err := tx.ExecContext(ctx, `UPDATE snapshot_names SET ready_snapshot_id=?,revision=revision+1
			WHERE organization_id=? AND name=? AND revision=? AND EXISTS(SELECT 1 FROM snapshots WHERE id=? AND state='ready')`,
			id, organization, out.Name, expected, id)
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		out.Status = "revision_conflict"
		if n == 1 {
			out.Status = "published"
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE snapshot_version_saves SET snapshot_id=?,publication=? WHERE operation_id=?`,
		id, out.Status, operationID); err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, "SELECT revision FROM snapshot_names WHERE organization_id=? AND name=?", organization, out.Name).Scan(&out.Revision)
	return &out, err
}

// SnapshotSelector accepts only immutable Snapshot IDs as versions.
func SnapshotSelector(from, name, version string) (string, string, error) {
	if from != "" {
		if name != "" || version != "" {
			return "", "", registry.ErrInvalid
		}
		var fixed bool
		name, version, fixed = strings.Cut(from, "@")
		if fixed && version == "" {
			return "", "", registry.ErrInvalid
		}
	}
	if !ValidName(name) || version != "" && !ValidName(version) {
		return "", "", registry.ErrInvalid
	}
	return name, version, nil
}

func ResolveVersion(ctx context.Context, tx *sql.Tx, organization, name, version string) (Snapshot, error) {
	if version == "" {
		return scan(tx.QueryRowContext(ctx, "SELECT "+columns+fromSnapshots+" WHERE n.organization_id=? AND n.name=? AND n.ready_snapshot_id=snapshots.id AND snapshots.state!='deleted'", organization, name))
	}
	return scan(tx.QueryRowContext(ctx, "SELECT "+columns+fromSnapshots+" WHERE n.organization_id=? AND n.name=? AND snapshots.id=? AND snapshots.state!='deleted'", organization, name, version))
}

func (c *Catalog) ListVersions(ctx context.Context, organization, actor, name string) (Versions, error) {
	out := Versions{Name: name, Items: []Snapshot{}}
	if !ValidName(name) {
		return out, registry.ErrInvalid
	}
	tx, err := c.DB.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(n.ready_snapshot_id,''),n.revision FROM snapshot_names n
		LEFT JOIN snapshot_version_saves v ON v.snapshot_id=n.ready_snapshot_id
		WHERE n.organization_id=? AND n.name=? AND (v.snapshot_id IS NULL OR v.shared=1 OR v.captured_by=?)`, organization, name, actor).
		Scan(&out.CurrentID, &out.Revision); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+fromSnapshots+" WHERE n.organization_id=? AND n.name=? AND (sv.shared=1 OR sv.captured_by=?) AND snapshots.state!='deleted' ORDER BY snapshots.created_at DESC,snapshots.id", organization, name, actor)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}

func Promote(ctx context.Context, tx *sql.Tx, organization, actor, name, id string, expected int64) (Promotion, error) {
	out := Promotion{Name: name}
	if !ValidName(name) || !ValidName(id) || expected < 1 {
		return out, registry.ErrInvalid
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(n.ready_snapshot_id,''),n.revision FROM snapshot_names n
		LEFT JOIN snapshot_version_saves v ON v.snapshot_id=n.ready_snapshot_id
		WHERE n.organization_id=? AND n.name=? AND (v.snapshot_id IS NULL OR v.shared=1 OR v.captured_by=?)`, organization, name, actor).
		Scan(&out.CurrentID, &out.Revision); err != nil {
		return out, err
	}
	if out.Revision != expected {
		return out, registry.ErrRevision
	}
	item, err := ResolveVersion(ctx, tx, organization, name, id)
	if err != nil {
		return out, err
	}
	if !item.Shared && item.CapturedBy != actor {
		return out, registry.ErrNotFound
	}
	if err := item.RequireLocal(); err != nil {
		return out, err
	}
	if out.CurrentID == id {
		return out, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE snapshot_names SET ready_snapshot_id=?,revision=revision+1 WHERE organization_id=? AND name=?", id, organization, name); err != nil {
		return out, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE snapshot_version_saves SET publication='published' WHERE snapshot_id=?", id); err != nil {
		return out, err
	}
	out.CurrentID, out.Revision, out.Changed = id, expected+1, true
	return out, registry.AppendEvent(ctx, tx, "snapshot", item.MachineID, "", map[string]any{"snapshot_id": id, "snapshot_name": name, "alias_revision": out.Revision}, false)
}

func PinLocal(ctx context.Context, tx *sql.Tx, id, owner string) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO snapshot_pins(snapshot_id,owner_kind,owner_id,created_at)
		SELECT id,'operation',?,? FROM snapshots s WHERE id=? AND state='ready'
		AND NOT EXISTS(SELECT 1 FROM snapshot_storage a WHERE a.snapshot_id=s.id AND a.residency='remote')
		ON CONFLICT DO NOTHING`, owner, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return registry.ErrConflict
	}
	return nil
}

func CompleteVersion(ctx context.Context, tx *sql.Tx, operationID, id, machineID string) error {
	result, err := PublishVersion(ctx, tx, operationID, id)
	if err != nil || result == nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "snapshot", machineID, operationID, map[string]any{
		"snapshot_id": id, "snapshot_name": result.Name, "publication": result.Status, "alias_revision": result.Revision,
	}, false)
}

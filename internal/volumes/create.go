package volumes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// DefaultMountPath is the default guest mount directory for attached data volumes (~ -> /home/pock).
const DefaultMountPath = "/home/pock/data"

// NormalizeMountPath expands ~/ shorthand to /home/pock and validates a canonical absolute mount directory.
func NormalizeMountPath(raw string) (string, error) {
	mount := strings.TrimSpace(raw)
	switch {
	case mount == "~":
		mount = "/home/pock"
	case strings.HasPrefix(mount, "~/"):
		mount = "/home/pock/" + strings.TrimPrefix(mount, "~/")
	}
	if len(mount) > 1 {
		mount = strings.TrimRight(mount, "/")
	}
	if mount == "/" || !path.IsAbs(mount) || path.Clean(mount) != mount || len(mount) > 4096 ||
		strings.IndexFunc(mount, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: select a canonical absolute mount directory (such as ~/data or /home/pock/data)", registry.ErrInvalid)
	}
	for _, reserved := range []string{"/dev", "/proc", "/sys"} {
		if nestedMount(reserved, mount) {
			return "", fmt.Errorf("%w: %s cannot be used as a volume mount directory", registry.ErrInvalid, mount)
		}
	}
	return mount, nil
}

// MountsOverlap reports whether two canonical mount paths are equal or nested.
func MountsOverlap(a, b string) bool {
	return nestedMount(a, b) || nestedMount(b, a)
}

// NormalizeCreateAttachments validates the whole request before choosing a Worker.
func NormalizeCreateAttachments(items []rt.CreateVolumeAttachment) error {
	if len(items) > 20 {
		return fmt.Errorf("%w: at most 20 data volumes per machine", registry.ErrInvalid)
	}
	for i := range items {
		item := &items[i]
		if item.Mode == "" {
			item.Mode = "rw"
		}
		if !nodeproto.ValidID(item.VolumeID) || (item.Mode != "rw" && item.Mode != "ro") {
			return fmt.Errorf("%w: select a volume, rw or ro mode, and a canonical absolute mount directory", registry.ErrInvalid)
		}
		mount, err := NormalizeMountPath(item.MountPath)
		if err != nil {
			return err
		}
		item.MountPath = mount
		for _, prior := range items[:i] {
			if prior.VolumeID == item.VolumeID || nestedMount(prior.MountPath, mount) || nestedMount(mount, prior.MountPath) {
				return fmt.Errorf("%w: repeated volume or overlapping mount directories", registry.ErrInvalid)
			}
		}
	}
	return nil
}

func nestedMount(parent, child string) bool {
	return parent == child || strings.HasPrefix(child, parent+"/")
}

func CreateRoute(ctx context.Context, db *sql.DB, owner string, items []rt.CreateVolumeAttachment) (rt.VolumeRoute, string, error) {
	var route rt.VolumeRoute
	var worker string
	for _, item := range items {
		volume, err := Get(ctx, db, owner, item.VolumeID)
		if err != nil {
			return route, worker, err
		}
		if route.RuntimeInstanceID != "" && (route != volume.VolumeRoute || worker != volume.WorkerID) {
			return route, worker, fmt.Errorf("%w: volumes must belong to the same Worker and Bundle", registry.ErrConflict)
		}
		route, worker = volume.VolumeRoute, volume.WorkerID
	}
	return route, worker, nil
}

// ClaimForCreate runs in the same writer transaction as the machine acceptance.
func ClaimForCreate(ctx context.Context, db *registry.Store, tx *sql.Tx, op registry.Operation, items []rt.CreateVolumeAttachment) error {
	route := rt.VolumeRoute{RuntimeInstanceID: op.RuntimeInstanceID, RuntimeBundleID: op.RuntimeBundleID}
	for _, item := range items {
		if err := db.CheckVolumeMutationTx(ctx, tx, op, item.VolumeID, route); err != nil {
			return err
		}
		var lifetime string
		var busy bool
		err := tx.QueryRowContext(ctx, `SELECT json_extract(v.worker_receipt_json,'$.lifecycle'),
			EXISTS(SELECT 1 FROM volume_attachments a LEFT JOIN volume_mount_paths m ON m.attachment_id=a.id
				WHERE a.volume_id=v.id AND a.state='reserved' AND (m.attachment_id IS NOT NULL OR EXISTS (
					SELECT 1 FROM json_each(v.worker_receipt_json,'$.attachments') j WHERE json_extract(j.value,'$.attachment_id')=a.id
					AND json_extract(j.value,'$.mode')='rw')))
			OR EXISTS(SELECT 1 FROM operations o WHERE o.kind='volume' AND o.state NOT IN ('succeeded','failed','cancelled')
				AND json_extract(o.request_json,'$.volume_id')=v.id)
			FROM volumes v WHERE id=? AND owner_id=?`, item.VolumeID, op.PrincipalID).Scan(&lifetime, &busy)
		if err != nil {
			return err
		}
		if lifetime != "persistent" {
			return fmt.Errorf("%w: only independent persistent volumes can be carried to a new machine", registry.ErrInvalid)
		}
		if busy {
			return fmt.Errorf("%w: volume %s is in use; detach it before creating the machine", registry.ErrConflict, item.VolumeID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO create_volume_claims(volume_id,operation_id) VALUES(?,?)`, item.VolumeID, op.ID); err != nil {
			return err
		}
	}
	return nil
}

type Mount struct {
	AttachmentID string
	Path         string
}

func BindingMounts(ctx context.Context, db *sql.DB, binding string) ([]Mount, error) {
	rows, err := db.QueryContext(ctx, `SELECT a.id,m.mount_path FROM volume_attachments a JOIN volume_mount_paths m ON m.attachment_id=a.id
		WHERE a.binding_id=? AND a.state='reserved' ORDER BY a.id`, binding)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var mounts []Mount
	for rows.Next() {
		var mount Mount
		if err := rows.Scan(&mount.AttachmentID, &mount.Path); err != nil {
			return nil, err
		}
		mounts = append(mounts, mount)
	}
	return mounts, rows.Err()
}

func HasClaim(ctx context.Context, db *sql.DB, operation, volume string) error {
	var claimed string
	if err := db.QueryRowContext(ctx, `SELECT operation_id FROM create_volume_claims WHERE volume_id=?`, volume).Scan(&claimed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return registry.ErrConflict
		}
		return err
	}
	if claimed != operation {
		return registry.ErrConflict
	}
	return nil
}

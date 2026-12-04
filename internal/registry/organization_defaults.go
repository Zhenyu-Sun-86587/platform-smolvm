package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const DefaultOrganizationMachineLimit = 50
const DefaultOrganizationSnapshotVersions = 1

type OrganizationMachineQuota struct {
	Used    int                       `json:"used"`
	Limit   int                       `json:"limit"`
	Request *OrganizationQuotaRequest `json:"request,omitempty"`
}

type OrganizationQuotaRequest struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organization_id"`
	RequestedLimit int    `json:"requested_limit"`
	Reason         string `json:"reason"`
	RequestedBy    string `json:"requested_by"`
	Approved       *bool  `json:"approved,omitempty"`
}

type OrganizationMachineQuotaError struct {
	Used, Limit, Requested int
}

func (e *OrganizationMachineQuotaError) Error() string {
	return fmt.Sprintf("organization machine limit reached (%d used of %d, %d requested)", e.Used, e.Limit, e.Requested)
}

func organizationMachineCount(ctx context.Context, q queryer, org string) (OrganizationMachineQuota, error) {
	var out OrganizationMachineQuota
	err := q.QueryRowContext(ctx, `SELECT COALESCE(d.machine_limit,?),
		(SELECT count(*) FROM machine_ownership own JOIN machines m ON m.id=own.machine_id
		 WHERE own.organization_id=o.id AND m.deleted_at IS NULL)
		FROM organizations o LEFT JOIN organization_defaults d ON d.organization_id=o.id WHERE o.id=?`,
		DefaultOrganizationMachineLimit, org).Scan(&out.Limit, &out.Used)
	return out, notFound(err)
}

// CheckOrganizationMachineQuotaTx runs before inserting any machine or Fork child.
func CheckOrganizationMachineQuotaTx(ctx context.Context, tx *sql.Tx, org string, add int) error {
	if org == "" || add == 0 {
		return nil
	}
	quota, err := organizationMachineCount(ctx, tx, org)
	if err != nil {
		return err
	}
	if add > quota.Limit-quota.Used {
		return &OrganizationMachineQuotaError{Used: quota.Used, Limit: quota.Limit, Requested: add}
	}
	return nil
}

func (s *Store) OrganizationMachineQuota(ctx context.Context, org string) (OrganizationMachineQuota, error) {
	var quota OrganizationMachineQuota
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		quota, err = organizationMachineCount(ctx, tx, org)
		if err != nil {
			return err
		}
		request := OrganizationQuotaRequest{OrganizationID: org}
		err = tx.QueryRowContext(ctx, `SELECT id,requested_limit,reason,requested_by,approved
		  FROM organization_quota_requests WHERE organization_id=? ORDER BY requested_at DESC,id DESC LIMIT 1`, org).
			Scan(&request.ID, &request.RequestedLimit, &request.Reason, &request.RequestedBy, &request.Approved)
		if err == nil {
			quota.Request = &request
		} else if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return err
	})
	return quota, err
}

func RequestOrganizationMachineQuota(ctx context.Context, tx *sql.Tx, org, principal string, limit int, reason string) (OrganizationQuotaRequest, error) {
	quota, err := organizationMachineCount(ctx, tx, org)
	if err != nil {
		return OrganizationQuotaRequest{}, err
	}
	if limit <= quota.Limit || limit > 1000 || len(reason) > 2000 {
		return OrganizationQuotaRequest{}, fmt.Errorf("%w: choose a machine limit above %d and at most 1000, with an optional reason of at most 2000 bytes", ErrInvalid, quota.Limit)
	}
	id, err := NewID("quota_")
	if err != nil {
		return OrganizationQuotaRequest{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO organization_quota_requests(id,organization_id,requested_limit,reason,requested_by,requested_at)
		VALUES(?,?,?,?,?,?)`, id, org, limit, reason, principal, time.Now().UnixMilli())
	return OrganizationQuotaRequest{ID: id, OrganizationID: org, RequestedLimit: limit, Reason: reason, RequestedBy: principal}, uniqueConflict(err)
}

func DecideOrganizationMachineQuota(ctx context.Context, tx *sql.Tx, org, id, approver string, approve bool) (OrganizationQuotaRequest, error) {
	out := OrganizationQuotaRequest{ID: id, OrganizationID: org}
	err := tx.QueryRowContext(ctx, `UPDATE organization_quota_requests SET approved=?,decided_by=?,decided_at=?
		WHERE organization_id=? AND id=? AND decided_at IS NULL RETURNING requested_limit,reason,requested_by,approved`,
		approve, approver, time.Now().UnixMilli(), org, id).Scan(&out.RequestedLimit, &out.Reason, &out.RequestedBy, &out.Approved)
	if err != nil {
		return out, notFound(err)
	}
	if approve {
		_, err = tx.ExecContext(ctx, `INSERT INTO organization_defaults(organization_id,machine_limit) VALUES(?,?)
			ON CONFLICT(organization_id) DO UPDATE SET machine_limit=max(machine_limit,excluded.machine_limit)`, org, out.RequestedLimit)
	}
	return out, err
}

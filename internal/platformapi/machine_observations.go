package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/servicehealth"
	"sandbox-platform/internal/templates"
)

func (s *Server) projectSystemStorage(ctx context.Context, v *machineView, t registry.Template, boot templates.Spec) error {
	if v.RootDiskBytes == 0 {
		v.RootDiskBytes = t.RootDiskBytes
	}
	if v.RootDiskBytes == 0 {
		size, err := s.templateDiskBytes(ctx, v.Binding, t.ImageDigest, boot.RootGenerationID)
		if err != nil {
			return err
		}
		v.RootDiskBytes = size
	}
	if v.RootDiskBytes == 0 {
		return nil
	}
	var resources map[string]json.RawMessage
	if len(v.Resources) != 0 {
		if err := json.Unmarshal(v.Resources, &resources); err != nil {
			return err
		}
	}
	if resources == nil {
		resources = make(map[string]json.RawMessage)
	}
	resources["storage_gib"] = lifecycle.JSON(float64(v.RootDiskBytes) / (1 << 30))
	v.Resources = lifecycle.JSON(resources)
	return nil
}

func (s *Server) templateDiskBytes(ctx context.Context, b *registry.Binding, digest, generation string) (uint64, error) {
	// Local verified images are immutable. Remote placements carry their own
	// Worker identity and may use a different generation name for the same image.
	local := b == nil || b.BundleRoute().Owner() == rt.LocalWorkerID
	if local {
		if size, ok := s.templateRootBytes.Load(digest); ok {
			return size.(uint64), nil
		}
	}
	if b != nil {
		var size uint64
		err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT a.capacity_bytes FROM artifact_placements a
			JOIN runtime_instances i ON i.id=a.runtime_instance_id
			WHERE i.worker_id=? AND i.id=? AND i.runtime_bundle_id=? AND a.content_digest=?
			AND (NOT ? OR a.local_generation_id=?)`, b.BundleRoute().Owner(), b.RuntimeInstanceID, b.RuntimeBundleID, digest, local, generation).Scan(&size)
		if !errors.Is(err, sql.ErrNoRows) {
			return size, err
		}
	}
	if !local {
		return 0, nil
	}
	for _, route := range s.Config.Runtime.Custom {
		if b != nil && (route.InstanceID != b.RuntimeInstanceID || route.Bundle != b.RuntimeBundleID) {
			continue
		}
		if size := route.MeasuredSystemDiskBytes(digest); size > 0 {
			s.templateRootBytes.Store(digest, size)
			return size, nil
		}
		if b == nil || route.WorkerSocket == "" {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		worker := workerclient.Client{Socket: route.WorkerSocket, Bundle: route.Bundle}
		size, err := worker.VerifyRoot(probe, generation, digest)
		if err == nil && size > 0 {
			s.templateRootBytes.Store(digest, uint64(size))
			return uint64(size), nil
		}
		break
	}
	return 0, ctx.Err()
}

func (s *Server) projectMachineHealth(ctx context.Context, v *machineView, verifiedSSH, refresh bool) error {
	if v.Health.Workload == "unknown" {
		switch v.PowerState {
		case registry.PowerStopped:
			v.Health.Workload = "stopped"
		case registry.PowerStandby, registry.PowerHibernated:
			v.Health.Workload = "paused"
		}
	}
	if v.BootMode == rt.BootSystem && v.Health.NetworkIdentity == "unknown" {
		switch {
		case v.Network != nil && refresh && v.PowerState == registry.PowerHibernated:
			probe, cancel := context.WithTimeout(ctx, 2*time.Second)
			endpoint := s.machinePrivateEndpoint(probe, v.Machine, *v.Network)
			cancel()
			if endpoint.State == "published" || endpoint.State == "reserved" {
				v.Health.NetworkIdentity = endpoint.State
			}
		case v.Network == nil && v.Binding.ExecutionEpoch == 0 && (v.Binding.WorkerID == "" || v.Binding.WorkerID == registry.LocalWorkerID):
			v.Health.NetworkIdentity = "no_private_network"
		}
	}
	if v.Health.Services != "unknown" {
		return nil
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT id, revision, kind, guest_port FROM services
		WHERE machine_id=? AND enabled=1`, v.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var total, ready, unavailable, stale int
	for rows.Next() {
		var svc service
		if err := rows.Scan(&svc.ID, &svc.Revision, &svc.Protocol, &svc.GuestPort); err != nil {
			return err
		}
		total++
		obs := s.serviceHealth.View(svc.ID, serviceObservationIdentity(svc, v.Binding), true, v.PowerState == registry.PowerRunning)
		switch {
		case obs.Status == "unavailable":
			unavailable++
		case obs.Status == "ready" && obs.Stage == servicehealth.StageWorkerUpstream:
			ready++
		case svc.Protocol == "ssh" && svc.GuestPort == lifecycle.SystemSSHPort && verifiedSSH && v.sshReady:
			ready++
		case obs.Status == "stale":
			stale++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case total == 0:
		v.Health.Services = "no_enabled_services"
	case unavailable == total:
		v.Health.Services = "unavailable"
	case unavailable > 0:
		v.Health.Services = "degraded"
	case ready == total:
		v.Health.Services = "ready"
	case ready > 0:
		v.Health.Services = "partially_observed"
	case stale == total:
		v.Health.Services = "stale"
	}
	return nil
}

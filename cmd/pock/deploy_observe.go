package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"

	"sandbox-platform/internal/deploy"
	"sandbox-platform/internal/deployobserve"
)

func newDeployObserver(fixturePath, localTarget string) (deploy.Observer, error) {
	var observe func(context.Context, deployobserve.Target) (deployobserve.Observation, error)
	switch {
	case fixturePath != "":
		fixture, err := deployobserve.OpenFixture(fixturePath)
		if err != nil {
			return nil, err
		}
		observe = fixture.Observe
	case localTarget != "":
		observe = func(ctx context.Context, target deployobserve.Target) (deployobserve.Observation, error) {
			if target.ID != localTarget {
				return deployobserve.Observation{}, fmt.Errorf("target %q was not selected for local observation", target.ID)
			}
			return deployobserve.Observe(ctx, target)
		}
	default:
		return nil, nil
	}
	return deploy.ObserverFunc(func(ctx context.Context, config deploy.Config, target deploy.Target) (deploy.Observation, error) {
		observationTarget := deploymentObservationTarget(target)
		observationTarget.CatalogWAL = config.Release != nil
		evidence, err := observe(ctx, observationTarget)
		if err != nil {
			return deploy.Observation{}, err
		}
		return deploymentObservation(evidence)
	}), nil
}

func deploymentObservationTarget(target deploy.Target) deployobserve.Target {
	p := target.Paths
	out := deployobserve.Target{
		ID: target.ID, Role: string(target.Role),
		SSHAddress: target.SSH.User + "@" + net.JoinHostPort(target.SSH.Host, strconv.Itoa(target.SSH.Port)),
		Paths: deployobserve.Paths{
			Root: p.Root, Config: p.Config, Data: p.Data, UnitDir: p.UnitDir, Lock: p.Lock,
			InstallState: p.InstallState, PlatformDB: p.PlatformDB, WorkerDB: p.WorkerDB,
			BundleHistory: p.BundleHistory, Backups: p.Backups,
		},
		Units: target.UnitNames(),
	}
	for _, artifact := range target.Artifacts {
		out.Artifacts = append(out.Artifacts, deployobserve.Artifact{ID: artifact.ID, Path: artifact.Path})
	}
	if pin := target.Bundle; pin != nil {
		out.Bundle = deployobserve.BundlePin{Manifest: pin.Manifest, Digest: pin.Digest, ReaderID: pin.ReaderID}
	}
	if worker := target.Worker; worker != nil {
		out.Worker = &deployobserve.WorkerProfile{
			KernelProfile: worker.KernelProfile, KernelRelease: worker.KernelRelease, KernelABI: worker.KernelABI,
			Clocksource: worker.RequiredClocksource, CPUFlags: worker.RequiredCPUFlags,
			NetworkNamespace: worker.NetworkNamespace, OverlayConfig: worker.OverlayConfig, OverlayDomains: target.EnabledRouteDomains(),
			SavedFilesUnit: worker.SavedFilesUnit,
		}
		if disk := worker.Disk; disk != nil {
			out.Worker.Disk = &deployobserve.Disk{Path: disk.Path, Identity: disk.Identity, MinimumBytes: disk.MinimumBytes}
		}
		if bucket := worker.BucketStorage; bucket != nil {
			out.Worker.BucketStorage = &deployobserve.BucketStorage{BrokerSocket: bucket.BrokerSocket, CacheDir: bucket.CacheDir}
		}
	}
	return out
}

func deploymentObservation(e deployobserve.Observation) (deploy.Observation, error) {
	recorded, err := json.Marshal(e)
	if err != nil {
		return deploy.Observation{}, err
	}
	out := deploy.Observation{
		Recorded: recorded,
		Install: deploy.InstallObservation{
			State: e.Install.State, Detail: e.Install.Detail, Revision: e.Install.Revision, Release: e.Install.Release,
			ReleaseDigest: e.Install.ReleaseDigest, ConfigDigest: e.Install.ConfigDigest,
			BundleDigest: e.Install.BundleDigest, ReaderID: e.Install.ReaderID,
		},
		Lock: deploy.LockObservation{
			State: e.Lock.State, Detail: e.Lock.Detail, Path: e.Lock.Path, Held: e.Lock.Held,
		},
		PlatformSchema:         deploymentSchemaObservation(e.PlatformSchema),
		WorkerSchema:           deploymentSchemaObservation(e.WorkerSchema),
		Bundle:                 deploymentBundleObservation(e.Bundle),
		ReaderHistory:          e.ReaderHistory.State,
		ReaderHistoryDetail:    e.ReaderHistory.Detail,
		ReaderReferencesState:  e.ReaderReferencesState.State,
		ReaderReferencesDetail: e.ReaderReferencesState.Detail,
		WorkerActivity:         e.WorkerActivity,
		WorkerBroker:           e.WorkerBroker,
	}
	for _, path := range e.Paths {
		out.Paths = append(out.Paths, deploy.PathObservation{
			State: path.State, Detail: path.Detail, Path: path.Path, Kind: path.Kind, Digest: path.Digest,
		})
	}
	for _, unit := range e.Units {
		out.Units = append(out.Units, deploy.UnitObservation{
			State: unit.State, Detail: unit.Detail, Name: unit.Name, Activity: unit.Activity, Digest: unit.Digest,
		})
	}
	for _, reader := range e.Readers {
		out.Readers = append(out.Readers, deploy.ReaderObservation{
			BundleObservation: deploymentBundleObservation(reader.Bundle), Security: reader.Security,
		})
	}
	for _, reference := range e.ReaderReferences {
		out.ReaderReferences = append(out.ReaderReferences, deploy.ReaderReference{
			Kind: reference.Kind, ID: reference.ID, BundleDigest: reference.BundleDigest, ReaderID: reference.ReaderID, TargetID: reference.TargetID,
		})
	}
	for _, capability := range e.Capabilities {
		out.Capabilities = append(out.Capabilities, deploy.CapabilityObservation{
			ID: capability.ID, State: capability.State, Detail: capability.Detail, Domain: capability.Domain, Value: capability.Value,
		})
	}
	return out, nil
}

func deploymentSchemaObservation(e *deployobserve.Schema) *deploy.SchemaObservation {
	if e == nil {
		return nil
	}
	return &deploy.SchemaObservation{State: e.State, Detail: e.Detail, Version: e.Version}
}

func deploymentBundleObservation(e deployobserve.Bundle) deploy.BundleObservation {
	return deploy.BundleObservation{State: e.State, Detail: e.Detail, Path: e.Path, Digest: e.Digest, ReaderID: e.ReaderID}
}

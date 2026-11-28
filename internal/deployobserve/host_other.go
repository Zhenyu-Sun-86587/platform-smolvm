//go:build !linux

package deployobserve

import (
	"context"
	"errors"
	"os"
)

func verifyRuntimeManifest([]byte, string, string) error {
	return errors.New("local RuntimeBundle observation requires Linux")
}

func openRead(path string) (*os.File, error) { return os.Open(path) }

func observeLock(path string) Lock {
	return Lock{Path: path, Evidence: Evidence{Unknown, "local installer lock observation requires Linux"}}
}

func observeUnit(_ context.Context, dir, name string) Unit {
	return Unit{Name: name, Activity: Unknown, Evidence: Evidence{Unknown, "local systemd observation requires Linux"}}
}

func observeWorker(context.Context, string, *WorkerProfile, []string) []Capability {
	return []Capability{{Evidence: Evidence{Unknown, "local Worker observation requires Linux"}, ID: "worker-host"}}
}

func observeWorkerFeatures(context.Context, *WorkerProfile, Bundle) []Capability { return nil }

func observeWorkerBroker(context.Context, string, string) string { return Unknown }

func linkCount(os.FileInfo) uint64 { return 0 }

func regularStamp(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}
	return info, err
}

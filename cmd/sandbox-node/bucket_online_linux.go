package main

import (
	"context"
	"os"

	"sandbox-platform/internal/nodegateway"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/storage"
)

func startBucketManager(ctx context.Context, config *storage.S3Config, routes map[nodeproto.Route]nodegateway.Route) error {
	socket := os.Getenv("SMOLVM_WORKER_BUCKET_SOCKET")
	cache := os.Getenv("SMOLVM_WORKER_BUCKET_CACHE")
	if socket == "" && cache == "" {
		return nil
	}
	if config == nil {
		return storage.ErrInvalid
	}
	provider, err := storage.NewS3(*config)
	if err != nil {
		return err
	}
	workers := make(map[string]storage.BucketWorker)
	for scope, route := range routes {
		if route.Worker.Socket != "" {
			workers[scope.BundleDigest] = storage.BucketWorker{
				Client: route.Worker, Reader: route.Reader, LoadManifest: route.LoadManifest,
			}
		}
	}
	_, err = storage.ListenBucketManager(ctx, provider, socket, cache, workers)
	return err
}

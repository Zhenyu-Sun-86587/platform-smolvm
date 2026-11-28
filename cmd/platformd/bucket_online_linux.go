package main

import (
	"context"
	"os"

	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/storage"
)

func startBucketManager(ctx context.Context, provider *storage.Provider, routes []customsmolvm.Route) error {
	socket := os.Getenv("SMOLVM_WORKER_BUCKET_SOCKET")
	cache := os.Getenv("SMOLVM_WORKER_BUCKET_CACHE")
	if socket == "" && cache == "" {
		return nil
	}
	workers := make(map[string]storage.BucketWorker)
	for _, route := range routes {
		if route.WorkerSocket != "" {
			workers[route.Bundle] = storage.BucketWorker{
				Client: workerclient.Client{Socket: route.WorkerSocket, Bundle: route.Bundle},
				Reader: route.Reader, LoadManifest: route.LoadManifest,
			}
		}
	}
	_, err := storage.ListenBucketManager(ctx, provider, socket, cache, workers)
	return err
}

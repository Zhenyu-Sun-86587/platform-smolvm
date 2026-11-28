package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"sandbox-platform/internal/nodegateway"
	"sandbox-platform/internal/storage"
)

func recoverBucketDisks(ctx context.Context, configPath, referencePath, attempt string) error {
	if referencePath == "" || attempt == "" {
		return errors.New("Bucket recovery requires both a saved closure reference and an attempt ID")
	}
	file, err := os.Open(referencePath)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 1<<20))
	decoder.DisallowUnknownFields()
	var ref storage.Ref
	if err := decoder.Decode(&ref); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("Bucket recovery requires one closure reference")
	}
	c, err := nodegateway.LoadConfig(configPath)
	if err != nil {
		return err
	}
	if c.BucketSilo == nil {
		return errors.New("Bucket recovery requires this Node's configured Silo")
	}
	routes, err := c.RuntimeRoutes()
	if err != nil {
		return err
	}
	var target storage.BucketWorker
	for scope, route := range routes {
		if scope.BundleDigest != ref.BundleDigest || route.Worker.Socket == "" || route.Reader != ref.ReaderID {
			continue
		}
		if target.Client.Socket != "" && target.Client != route.Worker {
			return errors.New("the Bucket reference matches multiple local Workers")
		}
		target = storage.BucketWorker{Client: route.Worker, Reader: route.Reader, LoadManifest: route.LoadManifest}
	}
	if target.Client.Socket == "" {
		return errors.New("no local Worker has the Bucket reference's verified Bundle and reader")
	}
	provider, err := storage.NewS3(*c.BucketSilo)
	if err != nil {
		return err
	}
	receipt, err := provider.RecoverBucketDisks(ctx, ref, target, attempt)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(receipt)
}

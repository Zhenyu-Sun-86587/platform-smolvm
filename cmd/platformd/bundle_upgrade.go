package main

import (
	"context"
	"fmt"
	"slices"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/nodes"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
)

func offlineBundleUpgrade(ctx context.Context, db *registry.Store, c config.Config, instance, previous string, drain bool) error {
	for _, route := range c.Runtime.Custom {
		if route.InstanceID != instance {
			continue
		}
		raw, err := route.LoadManifest()
		if err != nil {
			return err
		}
		if !drain {
			return db.UpgradeRuntimeBundle(ctx, route.Key(), route.Socket, previous, raw)
		}
		if route.Bundle != previous {
			return fmt.Errorf("old configured bundle differs from upgrade source")
		}
		if err := db.CheckBundleUpgrade(ctx, route.Key(), route.Socket); err != nil {
			return err
		}
		adapter, err := customsmolvm.New(route)
		if err != nil {
			return err
		}
		engine := lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route.Key(): adapter}), c)
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		return engine.DrainBundleWarmSlots(ctx, route.Key())
	}
	for _, node := range c.Nodes {
		for _, r := range node.Routes {
			if drain || r.RuntimeInstanceID != instance {
				continue
			}
			manifest, err := (customsmolvm.Route{Bundle: r.BundleDigest, Reader: r.Reader, Manifest: r.Manifest}).LoadManifest()
			if err != nil {
				return err
			}
			control, err := db.Control(ctx)
			if err != nil {
				return err
			}
			client, authority, err := nodes.NewClient(node, control, db)
			if err != nil {
				return err
			}
			defer client.CloseIdleConnections()
			call, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			hello, err := client.Handshake(call)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(hello.Routes, func(info nodeproto.RouteInfo) bool { return info.Route == r.Route }) {
				return fmt.Errorf("enrolled Worker did not confirm new bundle")
			}
			if err = db.PinWorkerJournal(ctx, authority, hello.Identity(), node.JournalID); err != nil {
				return err
			}
			route := rt.BundleRoute{InstanceID: instance, LocalInstanceID: r.LocalInstanceID, WorkerID: node.ID, BundleID: r.BundleDigest}
			return db.UpgradeRuntimeBundle(ctx, route, r.LocalInstanceID, previous, manifest)
		}
	}
	return fmt.Errorf("upgrade route %q is absent from config", instance)
}

package nodes

import (
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/managedoverlay"
	"sandbox-platform/internal/registry"
)

func OverlayController(db *registry.Store, definitions []config.ManagedRouteDomain, workers []*Worker) (*managedoverlay.Controller, error) {
	return managedoverlay.New(db, definitions, func(member config.ManagedRouteMember) managedoverlay.Endpoint {
		for _, worker := range workers {
			if member.WorkerID != worker.Authority.WorkerID {
				continue
			}
			for _, route := range worker.routes {
				if member.RuntimeInstanceID == route.RuntimeInstanceID {
					return worker.Client.Adapter(route.Route)
				}
			}
		}
		return nil
	})
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/guesttools"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/nodes"
	"sandbox-platform/internal/platformapi"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/smolvm"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/templates"
	"sandbox-platform/web"
)

func main() {
	if err := run(); err != nil {
		slog.Error("platformd", "error", err)
		os.Exit(1)
	}
}
func run() error {
	cfg := flag.String("config", "/etc/sandbox-platform/config.yaml", "operator configuration")
	check := flag.Bool("check-config", false, "validate config and exit")
	upgrade := flag.String("upgrade-runtime-instance", "", "offline self-host runtime instance to migrate")
	previous := flag.String("previous-bundle", "", "expected bundle digest before upgrade")
	drain := flag.Bool("drain-upgrade-slots", false, "retire this route's warm slots on its old bundle and exit")
	flag.Parse()
	if (*upgrade == "") != (*previous == "") || (*drain && *upgrade == "") {
		return fmt.Errorf("runtime upgrade requires both instance and previous digest")
	}
	c, err := config.Load(*cfg)
	if err != nil {
		return err
	}
	if *check {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	open := registry.Open
	if *drain {
		open = registry.OpenForBundleDrain
	}
	db, err := open(ctx, c.Database.Path)
	if err != nil {
		return err
	}
	defer db.Close()
	if *upgrade != "" {
		return offlineBundleUpgrade(ctx, db, c, *upgrade, *previous, *drain)
	}
	var owners int
	if err = db.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM principals").Scan(&owners); err != nil {
		return err
	}
	if owners == 0 {
		file := os.Getenv("SANDBOX_OWNER_PASSWORD_FILE")
		if file == "" {
			return fmt.Errorf("SANDBOX_OWNER_PASSWORD_FILE is required for first start")
		}
		pw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		user := os.Getenv("SANDBOX_OWNER_USER")
		if user == "" {
			user = "owner"
		}
		if _, err = auth.New(db).Bootstrap(ctx, user, strings.TrimSuffix(string(pw), "\n")); err != nil {
			return err
		}
	}
	if c.TemplatesFile != "" {
		raw, err := os.ReadFile(c.TemplatesFile)
		if err != nil {
			return err
		}
		var catalog []registry.Template
		if err = json.Unmarshal(raw, &catalog); err != nil {
			return err
		}
		for _, t := range catalog {
			if err = templates.VerifyLocal(c.Runtime.LocalImageDir, t); err != nil {
				return err
			}
			if err = db.EnsureTemplate(ctx, t); err != nil {
				return err
			}
		}
	}
	official, err := smolvm.New(c.Runtime.Socket, smolvm.WithLocalImageDir(c.Runtime.LocalImageDir), smolvm.WithStatusSocket(c.Runtime.StatusSocket))
	if err != nil {
		return err
	}
	custom := make(map[runtime.BundleRoute]runtime.Adapter, len(c.Runtime.Custom))
	allowedRoutes := make([]customsmolvm.Route, 0, len(c.Runtime.Custom))
	for _, route := range c.Runtime.Custom {
		adapter, err := customsmolvm.New(route)
		if err != nil {
			return err
		}
		manifest, err := route.LoadManifest()
		if err != nil {
			return fmt.Errorf("custom runtime %q: %w", route.InstanceID, err)
		}
		if err := db.RegisterRuntime(ctx, route.Key(), route.Socket, manifest); err != nil {
			return err
		}
		allowed, err := db.RuntimeBundleRouteAllowed(ctx, route.Bundle)
		if err != nil {
			return err
		}
		if allowed {
			custom[route.Key()] = adapter
			allowedRoutes = append(allowedRoutes, route)
		}
	}
	c.Runtime.Custom = allowedRoutes
	workers, err := nodes.Register(ctx, db, c.Nodes, custom)
	if err != nil {
		return err
	}
	engine := lifecycle.New(db, runtime.NewResolver(official, custom), c)
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	guestRelease, err := guesttools.LoadInstalled(executable)
	if err != nil {
		return fmt.Errorf("load installed System Guest CLI: %w", err)
	}
	if guestRelease != nil {
		engine.GuestTools = guestRelease
	}
	engine.ManagedOverlay, err = nodes.OverlayController(db, c.ManagedRouteDomains, workers)
	if err != nil {
		return err
	}
	catalog, err := snapshots.Open(db, c)
	if err != nil {
		return err
	}
	catalog.ArchiveProvider, err = c.SiloArchiveProvider()
	if err != nil {
		return fmt.Errorf("configure Snapshot Archive: %w", err)
	}
	if err := startBucketManager(ctx, catalog.ArchiveProvider, c.Runtime.Custom); err != nil {
		return fmt.Errorf("configure Worker Bucket storage: %w", err)
	}
	api := platformapi.New(engine, catalog, web.Handler())
	api.EnableLocalCapacityAdmission()
	workReady := make(chan struct{})
	if err := api.StartGuestRelays(ctx, workReady); err != nil {
		return err
	}
	ingressTLS, err := api.IngressTLS()
	if err != nil {
		return fmt.Errorf("configure platform ingress: %w", err)
	}
	health, err := newUpgradeHealth(*cfg+".upgrade-pending", api)
	if err != nil {
		return err
	}
	httpServer := &http.Server{Addr: c.API.Listen, Handler: health, TLSConfig: ingressTLS, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	listener, err := platformapi.ListenManagement(ctx, c.API.Listen)
	if err != nil {
		return fmt.Errorf("bind platform management listener: %w", err)
	}
	errs := make(chan error, 1)
	go func() {
		if c.API.TLSCert != "" {
			errs <- httpServer.ServeTLS(listener, c.API.TLSCert, c.API.TLSKey)
		} else {
			errs <- httpServer.Serve(listener)
		}
	}()
	nodesDone := make(chan struct{})
	go func() { defer close(nodesDone); nodes.Run(ctx, workers, engine, health.pending.Load) }()
	if err := health.await(ctx, errs); err != nil {
		stop()
		_ = httpServer.Close()
		<-nodesDone
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	close(workReady)
	api.StartIngress(ctx)
	go api.StartTCP(ctx)
	overlayDone := make(chan struct{})
	go func() { defer close(overlayDone); engine.ManagedOverlay.Run(ctx) }()
	backupDone := make(chan struct{})
	go func() { defer close(backupDone); backups.Run(ctx, db, c, *cfg, api.ReconcileMachineBackups) }()
	memoryDone := make(chan struct{})
	go func() { defer close(memoryDone); api.RunMemoryOptions(ctx) }()
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); engine.Run(ctx) }()
	agentSessionsDone := make(chan struct{})
	go func() { defer close(agentSessionsDone); api.RunAgentSessions(ctx) }()
	agentAuthDone := make(chan struct{})
	go func() { defer close(agentAuthDone); api.RunAgentAuth(ctx) }()
	automationDone := make(chan struct{})
	go func() { defer close(automationDone); api.RunAutomations(ctx) }()
	var result error
	select {
	case result = <-errs:
	case <-ctx.Done():
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdown)
	_ = httpServer.Close()
	<-memoryDone
	<-workerDone
	<-agentSessionsDone
	<-agentAuthDone
	<-automationDone
	<-backupDone
	<-overlayDone
	<-nodesDone
	if errors.Is(result, http.ErrServerClosed) {
		return nil
	}
	return result
}

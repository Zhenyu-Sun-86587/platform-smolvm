package lifecycle

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

type GuestTools interface {
	Digest() string
	Install(context.Context, rt.Adapter, registry.Binding, func(context.Context) error) error
}

type guestToolsAttempt struct {
	mu        sync.Mutex
	execution rt.ExecutionRef
	retryAt   time.Time
}

func (a *guestToolsAttempt) due(execution rt.ExecutionRef) bool {
	return a.execution != execution || !a.retryAt.IsZero() && !time.Now().Before(a.retryAt)
}

// Installed warm children do not receive the binary again. Synchronization of
// running machines is independent of Guest management and SSH readiness.
func (e *Engine) runGuestTools(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		e.syncGuestTools(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *Engine) syncGuestTools(ctx context.Context) {
	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return
	}
	machines, err := e.DB.ListMachines(ctx)
	if err != nil {
		return
	}
	active := make(map[string]bool, len(machines))
	for _, m := range machines {
		if m.CurrentBinding == nil || ctx.Err() != nil {
			continue
		}
		b := *m.CurrentBinding
		active[b.ID] = true
		if m.ActiveOperationID != "" || b.PowerState != registry.PowerRunning || b.GuestManagementStatus != "ready" || bindingRuntime(b).Legacy() {
			continue
		}
		if value, ok := e.guestToolsAttempts.Load(b.ID); ok {
			attempt := value.(*guestToolsAttempt)
			if !attempt.mu.TryLock() {
				continue
			}
			due := attempt.due(b.ExecutionRef())
			attempt.mu.Unlock()
			if !due {
				continue
			}
		}
		template, err := e.DB.GetTemplate(ctx, m.TemplateID)
		if err != nil || template.GuestRelease != rt.SystemBootProfile {
			continue
		}
		spec, err := templates.ReadSpec(template)
		if err != nil || spec.BootMode != rt.BootSystem {
			continue
		}
		adapter, err := e.ForBinding(b)
		if err != nil {
			continue
		}
		call, cancel := context.WithTimeout(ctx, 60*time.Second)
		e.installGuestTools(call, adapter, b)
		cancel()
	}
	if ctx.Err() == nil {
		e.guestToolsAttempts.Range(func(key, value any) bool {
			if !active[key.(string)] {
				e.guestToolsAttempts.CompareAndDelete(key, value)
			}
			return true
		})
	}
}

func (e *Engine) installGuestTools(ctx context.Context, adapter rt.Adapter, b registry.Binding) {
	value, _ := e.guestToolsAttempts.LoadOrStore(b.ID, &guestToolsAttempt{})
	attempt := value.(*guestToolsAttempt)
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	ref := b.ExecutionRef()
	if ctx.Err() != nil || !attempt.due(ref) {
		return
	}
	err := e.GuestTools.Install(ctx, adapter, b, func(call context.Context) error {
		current, err := e.DB.GetMachine(call, b.MachineID)
		if err != nil {
			return err
		}
		binding := current.CurrentBinding
		if binding == nil || binding.ID != b.ID || binding.ExecutionRef() != ref ||
			binding.PowerState != registry.PowerRunning || current.ActiveOperationID != "" {
			return registry.ErrStaleObservation
		}
		return nil
	})
	attempt.execution, attempt.retryAt = ref, time.Time{}
	if err != nil {
		attempt.retryAt = time.Now().Add(15 * time.Second)
		slog.Warn("System Guest CLI synchronization failed", "machine", b.MachineID, "error", err)
	}
}

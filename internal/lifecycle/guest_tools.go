package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type GuestTools interface {
	Digest() string
	Install(context.Context, rt.Adapter, registry.Binding, func(context.Context) error) error
}

const GuestToolsSyncPending = "GUEST_TOOLS_SYNC_PENDING"
const guestToolsAdmissionTimeout = 15 * time.Second

type guestToolsKey struct {
	binding   string
	execution rt.ExecutionRef
}

type guestToolsAttempt struct {
	lock    chan struct{}
	done    bool
	retryAt time.Time
	err     error
}

func (a *guestToolsAttempt) due() bool {
	return !a.done || a.err != nil && !time.Now().Before(a.retryAt)
}

// RequireGuestTools opens user execution only after the current guest has
// the release tools. Repeated requests reuse the proof for this execution.
func (e *Engine) RequireGuestTools(ctx context.Context, b registry.Binding) error {
	if e.GuestTools == nil || bindingRuntime(b).Legacy() {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, guestToolsAdmissionTimeout)
	defer cancel()
	for {
		err := e.installGuestTools(call, b)
		if err == nil {
			return nil
		}
		if !guestControlStarting(err) {
			break
		}
		// A cold launch can be committed before the native Guest control socket
		// exists. Wait here while the user command is still undispatched.
		select {
		case <-call.Done():
			return &Failure{Code: GuestToolsSyncPending, Message: "The guest CLI is updating. Retry the command shortly."}
		case <-time.After(time.Second):
		}
	}
	return &Failure{Code: GuestToolsSyncPending, Message: "The guest CLI is updating. Retry the command shortly."}
}

func guestControlStarting(err error) bool {
	var native *rt.Error
	return errors.As(err, &native) && native.Status == http.StatusServiceUnavailable && native.NativeCode == "E_NATIVE_UNAVAILABLE"
}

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
	// Capture existing keys before reading the registry. A newly published
	// execution admitted during the scan must retain its synchronization proof.
	existing := make(map[guestToolsKey]*guestToolsAttempt)
	e.guestToolsAttempts.Range(func(key, value any) bool {
		existing[key.(guestToolsKey)] = value.(*guestToolsAttempt)
		return true
	})
	machines, err := e.DB.ListMachines(ctx)
	if err != nil {
		return
	}
	for _, m := range machines {
		if ctx.Err() != nil {
			return
		}
		if m.CurrentBinding == nil {
			continue
		}
		b := *m.CurrentBinding
		key := guestToolsKey{b.ID, b.ExecutionRef()}
		delete(existing, key)
		if m.ActiveOperationID != "" || b.PowerState != registry.PowerRunning || b.GuestManagementStatus != "ready" || bindingRuntime(b).Legacy() {
			continue
		}
		if value, ok := e.guestToolsAttempts.Load(key); ok {
			attempt := value.(*guestToolsAttempt)
			select {
			case attempt.lock <- struct{}{}:
			default:
				continue
			}
			due := attempt.due()
			<-attempt.lock
			if !due {
				continue
			}
		}
		call, cancel := context.WithTimeout(ctx, 60*time.Second)
		_ = e.installGuestTools(call, b)
		cancel()
	}
	for key, value := range existing {
		e.guestToolsAttempts.CompareAndDelete(key, value)
	}
}

func (e *Engine) installGuestTools(ctx context.Context, b registry.Binding) error {
	ref := b.ExecutionRef()
	if b.PowerState != registry.PowerRunning || ref.InstanceID == "" || ref.IncarnationID == "" || ref.ExecutionEpoch < 1 {
		return registry.ErrStaleObservation
	}
	// A warm claim has already verified the release installed on its source.
	// The receipt applies to this child execution, including after a restart.
	var evidence nativeSSHEvidence
	if json.Unmarshal(b.GuestManagementEvidence, &evidence) == nil && evidence.Execution == ref && evidence.GuestToolsDigest == e.GuestTools.Digest() {
		return nil
	}
	key := guestToolsKey{b.ID, ref}
	value, ok := e.guestToolsAttempts.Load(key)
	if !ok {
		value, _ = e.guestToolsAttempts.LoadOrStore(key, &guestToolsAttempt{lock: make(chan struct{}, 1)})
	}
	attempt := value.(*guestToolsAttempt)
	select {
	case attempt.lock <- struct{}{}:
		defer func() { <-attempt.lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !attempt.due() {
		return attempt.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	attempt.err = e.applyGuestTools(ctx, b)
	attempt.done = true
	if attempt.err != nil {
		delay := 5 * time.Second
		if guestControlStarting(attempt.err) {
			delay = time.Second
		}
		attempt.retryAt = time.Now().Add(delay)
		slog.Warn("System Guest CLI synchronization failed", "machine", b.MachineID, "error", attempt.err)
	}
	return attempt.err
}

func (e *Engine) applyGuestTools(ctx context.Context, b registry.Binding) error {
	profile, _, release, err := e.systemGuestProfile(ctx, b)
	if err != nil || profile.BootMode != rt.BootSystem || release != rt.SystemBootProfile {
		return err
	}
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	return e.GuestTools.Install(ctx, adapter, b, func(call context.Context) error {
		current, err := e.DB.GetMachine(call, b.MachineID)
		if err != nil {
			return err
		}
		binding := current.CurrentBinding
		if current.DeletedAt != nil || binding == nil || binding.ID != b.ID || binding.ExecutionRef() != b.ExecutionRef() ||
			binding.PowerState != registry.PowerRunning {
			return registry.ErrStaleObservation
		}
		return nil
	})
}

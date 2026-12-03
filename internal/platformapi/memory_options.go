package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/deployobserve"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type memoryOptions struct {
	Hugepage2MB bool `json:"hugepage_2mb"`
	TrustedKSM  bool `json:"trusted_ksm"`
}

func (o memoryOptions) with(p *workerclient.MemoryOptionsPatch) memoryOptions {
	if p != nil {
		if p.Hugepage2MB != nil {
			o.Hugepage2MB = *p.Hugepage2MB
		}
		if p.TrustedKSM != nil {
			o.TrustedKSM = *p.TrustedKSM
		}
	}
	return o
}

type memoryCapabilities struct {
	THPAvailable          bool   `json:"thp_available"`
	THPMode               string `json:"thp_mode"`
	KernelCowABI          bool   `json:"kernel_cow_abi"`
	KernelCowPMDSupported bool   `json:"kernel_cow_pmd_supported"`
	KSMAvailable          bool   `json:"ksm_available"`
	WorkerRPCSupported    bool   `json:"worker_rpc_supported"`
}

type memoryTelemetry struct {
	KSMActive    bool    `json:"ksm_active"`
	PagesSharing uint64  `json:"pages_sharing"`
	SavedMiB     float64 `json:"saved_mib"`
	KSMStatus    string  `json:"ksm_status"`
}

func (m *memoryTelemetry) sharing(pages uint64) {
	m.PagesSharing = pages
	m.SavedMiB = float64(pages) * float64(os.Getpagesize()) / (1 << 20)
}

type memoryOptionsView struct {
	memoryOptions
	Revision     int64              `json:"revision"`
	Editable     bool               `json:"editable"`
	PendingApply bool               `json:"pending_apply,omitempty"`
	Capabilities memoryCapabilities `json:"capabilities"`
	Telemetry    memoryTelemetry    `json:"telemetry"`
}

func hostMemoryOptions(sysKernel string) memoryOptionsView {
	read := func(path string) string {
		raw, _ := os.ReadFile(filepath.Join(sysKernel, path))
		return strings.TrimSpace(string(raw))
	}
	var v memoryOptionsView
	c, t := &v.Capabilities, &v.Telemetry
	c.THPMode = "unavailable"
	for _, mode := range strings.Fields(read("mm/transparent_hugepage/enabled")) {
		if strings.HasPrefix(mode, "[") && strings.HasSuffix(mode, "]") {
			c.THPMode = strings.Trim(mode, "[]")
			c.THPAvailable = true // sysfs exposes the THP facility independently of its current mode
		}
	}
	c.KernelCowABI = deployobserve.SupportsKernelCowV1([]byte(read("smolvm_cow/abi")))
	mask, _ := strconv.ParseUint(read("smolvm_cow/features"), 0, 64)
	c.KernelCowPMDSupported = c.KernelCowABI && mask&(1<<2) != 0
	run := read("mm/ksm/run")
	c.KSMAvailable = run == "0" || run == "1" || run == "2"
	t.KSMActive = run == "1"
	t.KSMStatus = "idle"
	if t.KSMActive {
		t.KSMStatus = "running"
	}
	pages, _ := strconv.ParseUint(read("mm/ksm/pages_sharing"), 10, 64)
	t.sharing(pages)
	return v
}

func unsupportedMemoryRPC(err error) bool {
	var fault *workerclient.Fault
	return errors.As(err, &fault) && (fault.Code == "E_UNKNOWN_METHOD" || fault.Code == "E_CAPABILITY_UNSUPPORTED")
}

func (v *memoryOptionsView) observe(status workerclient.MemoryOptionsStatus) {
	v.memoryOptions = memoryOptions{*status.Hugepage2MB, *status.TrustedKSM}
	v.Capabilities.WorkerRPCSupported = true
	v.Capabilities.THPAvailable = status.THPAvailable
	v.Capabilities.KernelCowPMDSupported = status.KernelCowPMDSupported
	v.Capabilities.KSMAvailable = status.KSMAvailable
	v.Telemetry.KSMActive = status.KSMActive
	v.Telemetry.KSMStatus = status.KSMStatus
	v.Telemetry.sharing(status.PagesSharing)
}

func (s *Server) observedMemoryOptions(ctx context.Context) (memoryOptionsView, error) {
	worker, unique := s.memoryWorker()
	v := hostMemoryOptions("/sys/kernel")
	v.Editable = unique
	if worker.Socket != "" {
		status, err := worker.GetMemoryOptions(ctx)
		if err == nil {
			v.observe(status)
		} else if !unsupportedMemoryRPC(err) {
			return v, fmt.Errorf("%w: read local worker memory options: %v", rt.ErrUnavailable, err)
		}
	}
	return v, nil
}

// The committed platform preference takes precedence over the deployment default.
// Reconcile absolute values so a lost reply or worker upgrade is safe to retry.
func (s *Server) deliverMemoryOptions(ctx context.Context, patch *workerclient.MemoryOptionsPatch, live *memoryOptionsView, force bool) error {
	desired := live.memoryOptions.with(patch)
	if live.Capabilities.WorkerRPCSupported && (force || live.memoryOptions != desired) {
		worker, _ := s.memoryWorker()
		status, err := worker.SetMemoryOptions(ctx, *patch)
		if unsupportedMemoryRPC(err) {
			fallback := hostMemoryOptions("/sys/kernel")
			live.Capabilities, live.Telemetry = fallback.Capabilities, fallback.Telemetry
		} else if err != nil {
			return fmt.Errorf("%w: apply local worker memory options: %v", rt.ErrUnavailable, err)
		} else {
			live.observe(status)
			if live.memoryOptions != live.memoryOptions.with(patch) {
				return fmt.Errorf("%w: worker did not apply memory options", rt.ErrUnavailable)
			}
			return nil
		}
	}
	live.memoryOptions = desired
	return nil
}

func (s *Server) memoryOptionsRoutes() {
	const path = "/v1/system/memory-options"
	s.route("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("admin", ""); err != nil {
			return err
		}
		s.memoryOptionsMu.Lock()
		defer s.memoryOptionsMu.Unlock()
		v, err := s.observedMemoryOptions(r.Context())
		if err != nil {
			return err
		}
		saved, err := s.readSettings(r.Context(), s.DB.ReadDB())
		if err != nil {
			return err
		}
		desired := v.memoryOptions.with(saved.MemoryOptions)
		v.PendingApply = v.Capabilities.WorkerRPCSupported && desired != v.memoryOptions
		v.memoryOptions = desired
		v.Revision = saved.Revision
		return write(w, 200, v)
	})
	s.route("PATCH "+path, s.patchMemoryOptions)
}

func (s *Server) patchMemoryOptions(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize("admin", ""); err != nil {
		return err
	}
	// The route wrapper checks Origin and the session-bound CSRF token for cookie writes.
	if r.Header.Get("Authorization") != "" {
		return auth.ErrForbidden
	}
	var patch map[string]*bool
	if err := decode(r, &patch); err != nil {
		return err
	}
	if len(patch) == 0 {
		return registry.ErrInvalid
	}
	for key, value := range patch {
		if value == nil || (key != "hugepage_2mb" && key != "trusted_ksm") {
			return registry.ErrInvalid
		}
	}
	rev, err := revision(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	s.memoryOptionsMu.Lock()
	defer s.memoryOptionsMu.Unlock()
	env := envelope(r, p, patch)
	env.ExpectedRevision = rev
	raw, found, err := s.DB.CheckMutation(ctx, env)
	if err != nil {
		return err
	}
	// Store the desired settings and a pending receipt atomically before touching
	// the worker. A retry can finish delivery after a crash or lost socket reply.
	var reservation struct {
		Pending *memoryOptionsView `json:"pending"`
	}
	if found {
		if err := json.Unmarshal(raw, &reservation); err != nil {
			return err
		}
		if reservation.Pending == nil {
			return write(w, 200, raw)
		}
	}
	live, err := s.observedMemoryOptions(ctx)
	if err != nil {
		return err
	}
	if !live.Editable {
		return fmt.Errorf("%w: ambiguous local memory broker", rt.ErrUnavailable)
	}
	if !found {
		raw, _, err = s.DB.Mutate(ctx, env, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			saved, err := s.readSettings(ctx, tx)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if rev != saved.Revision {
				return registry.MutationResult{}, registry.ErrRevision
			}
			result := live
			if saved.MemoryOptions == nil {
				saved.MemoryOptions = &workerclient.MemoryOptionsPatch{}
			}
			if v := patch["hugepage_2mb"]; v != nil {
				saved.MemoryOptions.Hugepage2MB = v
			}
			if v := patch["trusted_ksm"]; v != nil {
				saved.MemoryOptions.TrustedKSM = v
			}
			result.memoryOptions = live.memoryOptions.with(saved.MemoryOptions)
			saved.Revision++
			result.Revision = saved.Revision
			if _, err = tx.ExecContext(ctx, "UPDATE meta SET settings_json=? WHERE id=1", string(lifecycle.JSON(saved))); err != nil {
				return registry.MutationResult{}, err
			}
			reservation.Pending = &result
			return registry.MutationResult{Response: lifecycle.JSON(reservation)}, registry.AppendEvent(ctx, tx, "maintenance", "", "", result, true)
		})
		if err != nil {
			return err
		}
	}
	receipt := reservation.Pending
	// An old idempotency key must never restore a superseded preference.
	saved, err := s.readSettings(ctx, s.DB.ReadDB())
	if err != nil {
		return err
	}
	if saved.MemoryOptions != nil {
		// Dispatch the current overrides, even on retry. Untouched deployment
		// flags remain unset in the worker catalog. Finish a pending write even
		// when its requested value already matches the deployment default.
		if err = s.deliverMemoryOptions(ctx, saved.MemoryOptions, &live, receipt.Revision == saved.Revision); err != nil {
			return err
		}
		if receipt.Revision == saved.Revision {
			receipt.memoryOptions = live.memoryOptions
			receipt.Capabilities, receipt.Telemetry = live.Capabilities, live.Telemetry
		}
	}
	body := lifecycle.JSON(receipt)
	if err := s.DB.CompleteMutation(ctx, env, raw, body); err != nil {
		return err
	}
	return write(w, 200, body)
}

func (s *Server) reconcileMemoryOptions(ctx context.Context) {
	s.memoryOptionsMu.Lock()
	defer s.memoryOptionsMu.Unlock()
	saved, err := s.readSettings(ctx, s.DB.ReadDB())
	if err != nil || saved.MemoryOptions == nil {
		return
	}
	live, err := s.observedMemoryOptions(ctx)
	if err == nil {
		_ = s.deliverMemoryOptions(ctx, saved.MemoryOptions, &live, false)
	}
}

// RunMemoryOptions retries committed preferences after a worker restarts or gains RPC support.
func (s *Server) RunMemoryOptions(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		s.reconcileMemoryOptions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

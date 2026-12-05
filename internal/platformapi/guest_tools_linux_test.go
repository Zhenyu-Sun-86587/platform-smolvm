package platformapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type guestToolsFixture struct {
	started   chan rt.ExecutionRef
	finish    chan struct{}
	err       error
	coldStart bool
	calls     atomic.Int32
}

func (*guestToolsFixture) Digest() string { return "guest-tool-release" }

func (f *guestToolsFixture) Install(ctx context.Context, _ rt.Adapter, b registry.Binding, authorize func(context.Context) error) error {
	if err := authorize(ctx); err != nil {
		return err
	}
	attempt := f.calls.Add(1)
	f.started <- b.ExecutionRef()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.finish:
		if f.coldStart && attempt == 1 {
			return &rt.Error{Status: http.StatusServiceUnavailable, NativeCode: "E_NATIVE_UNAVAILABLE"}
		}
		return f.err
	}
}

type guestToolsExecFixture struct {
	rt.Adapter
	workerclient.LifecycleControl
	opens atomic.Int32
}

func (f *guestToolsExecFixture) OpenScopedGuest(context.Context, workerclient.Execution) (net.Conn, error) {
	f.opens.Add(1)
	return nil, rt.ErrInvalid
}

type warmingGuestToolsRuntime struct {
	managedSSHTunnelRuntime
	started chan rt.ExecutionRef
	ready   chan struct{}
}

func (f warmingGuestToolsRuntime) GuestPing(ctx context.Context, ref rt.ExecutionRef) error {
	f.started <- ref
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.ready:
		return nil
	}
}

func TestColdExecAndManagedSSHRequireGuestRelease(t *testing.T) {
	for _, name := range []string{"sync", "cold control starting", "retryable failure"} {
		t.Run(name, func(t *testing.T) {
			runtime := warmingGuestToolsRuntime{started: make(chan rt.ExecutionRef, 1), ready: make(chan struct{})}
			s, owner := managedSSHTunnelFixtureWithRuntime(t, runtime)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := s.DB.DB().ExecContext(ctx, `UPDATE templates SET guest_release='system-debian-v1' WHERE id='system';
				UPDATE runtime_bindings SET power_state='running' WHERE id='binding'`); err != nil {
				t.Fatal(err)
			}
			b, err := s.DB.GetBinding(ctx, "binding")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.DB.ObserveMachine(ctx, b.ID, registry.Observation{GuestManagementStatus: "ready",
				GuestManagementEvidence: lifecycle.JSON(map[string]any{"ssh_execution": b.ExecutionRef(), "hostname": "machine"}),
			}); err != nil {
				t.Fatal(err)
			}
			tools := &guestToolsFixture{started: make(chan rt.ExecutionRef, 3), finish: make(chan struct{}), coldStart: name == "cold control starting"}
			if name == "retryable failure" {
				tools.err = rt.ErrUnavailable
			}
			s.Engine.GuestTools = tools
			adapter := &guestToolsExecFixture{}
			dispatch := func() error {
				return s.dispatchGuestExec(ctx, owner, execRecord{Machine: b.MachineID}, b, adapter, rt.ExecSessionRequest{}, nil, nil)
			}
			execDone := make(chan error, 1)
			go func() { execDone <- dispatch() }()
			select {
			case ref := <-tools.started:
				if ref != b.ExecutionRef() || adapter.opens.Load() != 0 {
					t.Fatalf("exec opened before checking its release, ref %v", ref)
				}
			case err := <-execDone:
				t.Fatalf("exec returned without synchronizing the release: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			sshDone := make(chan error, 1)
			go func() { sshDone <- s.awaitManagedSSHIdentity(ctx, b) }()
			select {
			case err := <-sshDone:
				t.Fatalf("SSH returned before the same release check completed: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			close(tools.finish)
			if tools.coldStart {
				select {
				case ref := <-runtime.started:
					if ref != b.ExecutionRef() || tools.calls.Load() != 1 || adapter.opens.Load() != 0 {
						t.Fatalf("not waiting for the exact cold execution: %v", ref)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				close(runtime.ready)
			}
			execErr, sshErr := <-execDone, <-sshDone
			wantCalls := int32(1)
			if tools.coldStart {
				wantCalls++
			}
			if tools.calls.Load() != wantCalls {
				t.Fatalf("synchronized the same execution %d times", tools.calls.Load())
			}
			if tools.err == nil {
				if !errors.Is(execErr, rt.ErrInvalid) || sshErr != nil || adapter.opens.Load() != 1 {
					t.Fatalf("execution did not continue after release proof: exec=%v, ssh=%v", execErr, sshErr)
				}
				if err := dispatch(); !errors.Is(err, rt.ErrInvalid) || tools.calls.Load() != wantCalls || adapter.opens.Load() != 2 {
					t.Fatalf("repeated exec did not reuse the release check: %v", err)
				}
				if _, err := s.DB.DB().ExecContext(ctx, `UPDATE runtime_bindings SET execution_epoch=5,incarnation_id='vmm-5' WHERE id='binding'`); err != nil {
					t.Fatal(err)
				}
				newExecution, err := s.DB.GetBinding(ctx, "binding")
				if err != nil {
					t.Fatal(err)
				}
				newExecution.GuestManagementEvidence = lifecycle.JSON(map[string]any{"ssh_execution": b.ExecutionRef(), "guest_tools_digest": tools.Digest()})
				if err := s.RequireGuestTools(ctx, newExecution); err != nil || tools.calls.Load() != wantCalls+1 {
					t.Fatalf("new execution reused a stale release check: %v", err)
				}
				warm := b
				warm.ExecutionEpoch, warm.IncarnationID = 6, "warm-vmm"
				warm.GuestManagementEvidence = lifecycle.JSON(map[string]any{"ssh_execution": warm.ExecutionRef(), "guest_tools_digest": tools.Digest()})
				if err := s.RequireGuestTools(ctx, warm); err != nil || tools.calls.Load() != wantCalls+1 {
					t.Fatalf("warm release proof caused another guest call: %v", err)
				}
				return
			}
			if adapter.opens.Load() != 0 {
				t.Fatal("exec opened with stale guest tools")
			}
			for _, err := range []error{execErr, sshErr} {
				if err == nil {
					t.Fatal("guest access accepted stale tools")
				}
				response := httptest.NewRecorder()
				fail(response, httptest.NewRequest("POST", "/", nil), err)
				if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" || !strings.Contains(response.Body.String(), lifecycle.GuestToolsSyncPending) {
					t.Fatalf("missing retryable guest update error: %d %s", response.Code, response.Body)
				}
			}
		})
	}
}

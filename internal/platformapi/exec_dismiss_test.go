package platformapi

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
)

func TestDismissTerminalSessions(t *testing.T) {
	f := newM12StorageFixture(t)
	owner, err := f.Auth.Authenticate(t.Context(), f.manageToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ power, state string }{{"running", "running"}, {"running", "lost"}, {"stopped", "failed"}, {"hibernated", "exited"}, {"standby", "closed"}} {
		t.Run(tt.power+"-"+tt.state, func(t *testing.T) {
			if _, err := f.DB.DB().Exec(`UPDATE runtime_bindings SET power_state=? WHERE id='m12-binding';
			INSERT INTO exec_sessions(id,machine_id,binding_id,upstream_exec_id,principal_id,spec_hash,state)
			VALUES ('exec_dismiss','m_storage','m12-binding','up_dismiss',?,'spec',?)`, tt.power, owner.ID, tt.state); err != nil {
				t.Fatal(err)
			}
			var disconnected chan error
			if tt.state == "running" {
				client, peer := net.Pipe()
				defer peer.Close()
				peer.SetDeadline(time.Now().Add(3 * time.Second))
				disconnected = make(chan error, 1)
				go func() {
					for _, reply := range []string{fmt.Sprintf(`{"status":"pong","version":1,"capabilities":[%q]}`, rt.SystemExecStreamCapability), `{"status":"started"}`} {
						var size uint32
						if err := binary.Read(peer, binary.BigEndian, &size); err != nil {
							disconnected <- err
							return
						}
						if _, err := io.CopyN(io.Discard, peer, int64(size)); err != nil {
							disconnected <- err
							return
						}
						frame := binary.BigEndian.AppendUint32(nil, uint32(len(reply)))
						if _, err := peer.Write(append(frame, []byte(reply)...)); err != nil {
							disconnected <- err
							return
						}
					}
					_, err := peer.Read(make([]byte, 1))
					disconnected <- err
				}()
				stream := execbridge.New(0, "starting")
				session, err := execbridge.StartGuest(t.Context(), client, stream, rt.ExecSessionRequest{TTY: true}, func(context.Context) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				f.guestExecs.Store("exec_dismiss", &guestExec{session: session})
				defer f.guestExecs.Delete("exec_dismiss")
			}
			f.request("DELETE", "/v1/execs/exec_dismiss", "{}", "", f.readToken, 0, 403, nil)
			var result struct{ Dismissed bool }
			f.request("DELETE", "/v1/execs/exec_dismiss", "{}", "", f.manageToken, 0, 200, &result)
			if !result.Dismissed {
				t.Fatal(result)
			}
			if disconnected != nil {
				if err := <-disconnected; err != io.EOF {
					t.Fatalf("PTY socket remained open: %v", err)
				}
			}
			f.request("GET", "/v1/execs/exec_dismiss", "", "", f.manageToken, 0, 404, nil)
			var page struct{ Items []execResponse }
			f.request("GET", "/v1/machines/m_storage/execs", "", "", f.manageToken, 0, 200, &page)
			if len(page.Items) != 0 {
				t.Fatal(page)
			}
		})
	}
}

type dismissRuntime struct {
	rt.Adapter
	runtime, exec string
	err           error
}

func (d *dismissRuntime) DeleteExec(_ context.Context, runtime, exec string) error {
	d.runtime, d.exec = runtime, exec
	return d.err
}

func TestDismissRuntimeOwnedTerminal(t *testing.T) {
	f := newM12StorageFixture(t)
	owner, err := f.Auth.Authenticate(t.Context(), f.manageToken)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &dismissRuntime{err: rt.ErrUnavailable}
	f.Engine = lifecycle.New(f.DB, rt.NewResolver(adapter, nil), f.Config)
	_, err = f.DB.DB().Exec(`UPDATE runtime_bindings SET status='retired' WHERE id='m12-binding';
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash) VALUES
		('legacy-binding','m_storage',2,'legacy-vm','current','legacy-tasks','spec');
		UPDATE machines SET current_binding_id='legacy-binding',binding_generation=2 WHERE id='m_storage';
		INSERT INTO exec_sessions(id,machine_id,binding_id,upstream_exec_id,principal_id,spec_hash,state)
		VALUES ('exec_legacy','m_storage','legacy-binding','native-pty',?,'spec','running')`, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.request("DELETE", "/v1/execs/exec_legacy", "", "", f.manageToken, 0, 503, nil)
	adapter.err = nil
	f.request("DELETE", "/v1/execs/exec_legacy", "", "", f.manageToken, 0, 200, nil)
	if adapter.runtime != "legacy-vm" || adapter.exec != "native-pty" {
		t.Fatal(adapter)
	}
	f.request("GET", "/v1/execs/exec_legacy", "", "", f.manageToken, 0, 404, nil)
}

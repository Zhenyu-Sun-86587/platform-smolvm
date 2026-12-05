package platformapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/crypto/ssh"
	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const managedSSHProtocol = "sandbox.tunnel.v1"
const managedSSHKeyHeader = "X-Sandbox-SSH-Public-Key"

func managedSSHUserKey(h http.Header) (ssh.PublicKey, error) {
	values := h.Values(managedSSHKeyHeader)
	// Plain Ed25519 is always the same-sized OpenSSH blob. The exact encoding
	// excludes certs, authorized_keys options, comments and request ambiguity.
	if len(values) != 1 || len(values[0]) != 80 || !strings.HasPrefix(values[0], "ssh-ed25519 ") {
		return nil, registry.ErrInvalid
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(values[0]))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 ||
		strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(key)), "\n") != values[0] {
		return nil, registry.ErrInvalid
	}
	return key, nil
}

// Managed SSH is an intrinsic System management path. The manage permission
// already authorizes root Guest exec. Publication permissions and settings
// govern the unflagged tunnel. The machine SSH ingress switch gates both paths.
func (s *Server) managedSSHTunnel(w http.ResponseWriter, r *http.Request, mid string) error {
	if r.Header.Get("Authorization") == "" {
		return auth.ErrUnauthenticated
	}
	p, err := s.streamPrincipal(r, "")
	if err != nil {
		return err
	}
	if err = p.Authorize(auth.ActionManage, mid); err != nil {
		return err
	}
	sshRevision, err := s.sshIngressRevision(r.Context(), mid)
	if err != nil {
		return err
	}
	protocols := strings.Split(strings.Join(r.Header.Values("Sec-WebSocket-Protocol"), ","), ",")
	for i := range protocols {
		protocols[i] = strings.TrimSpace(protocols[i])
	}
	direct := slices.Contains(protocols, terminalProtocol)
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !direct && !slices.Contains(protocols, managedSSHProtocol) {
		return registry.ErrInvalid
	}
	var userKey ssh.PublicKey
	if !direct {
		userKey, err = managedSSHUserKey(r.Header)
		if err != nil {
			return err
		}
	}
	admission, cancel := context.WithTimeout(r.Context(), time.Duration(s.Config.Gateway.WaitSeconds)*time.Second)
	defer cancel()
	before, worker, err := s.managedSSHBinding(admission, mid)
	if err != nil {
		return err
	}
	// Wake may promote the execution epoch, while replacing the binding or its
	// runtime slot requires a fresh request.
	reauthorize := func(ctx context.Context) error {
		if err := s.checkSSHIngress(ctx, mid, sshRevision); err != nil {
			return err
		}
		_, err := s.currentManagedSSHBinding(ctx, before)
		return err
	}
	b, release, err := s.AccessAt(admission, p, mid, lifecycle.AccessEndpoint{
		Trigger: "api_access", Revision: 1, Reauthorize: reauthorize,
	})
	if err != nil {
		return err
	}
	defer release()
	if err := s.awaitManagedSSHIdentity(admission, b); err != nil {
		return err
	}
	var key string
	var hostKey []byte
	if direct {
		key, err = s.SSHHostPublicKey(mid)
	} else {
		var public []byte
		hostKey, public, err = s.SSHHostKey(mid)
		defer clear(hostKey)
		key = strings.TrimSpace(string(public))
	}
	if err != nil {
		return err
	}
	check := func(ctx context.Context) error {
		if err := s.checkSSHIngress(ctx, mid, sshRevision); err != nil {
			return err
		}
		return s.checkManagedSSHExecution(ctx, p, b, key)
	}
	resolved, err := s.resolveEnvironment(admission, b, nil)
	if err != nil {
		return err
	}
	agent, err := worker.OpenScopedGuest(admission, lifecycle.WorkerExecution(b))
	if err != nil {
		return &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "the Worker could not open the current Guest Agent"}
	}
	defer agent.Close()
	source, endSource, err := s.issueLiveBridgeSource(bridgeSSHStream, p, b, &resolved.Values, check)
	if err != nil {
		return err
	}
	defer endSource()
	var stream *execbridge.SSHDStream
	protocol := terminalProtocol
	if !direct {
		protocol = managedSSHProtocol
		stream, err = execbridge.OpenManagedSSHD(admission, agent, userKey, hostKey, resolved.Values, check)
		clear(hostKey)
		switch {
		case errors.Is(err, execbridge.ErrSSHEnvironment):
			return &lifecycle.Failure{Code: "ENVIRONMENT_SSH_VALUE_UNSUPPORTED", Message: err.Error()}
		case errors.Is(err, rt.ErrUnsupported):
			return managedSSHCapability("MANAGED_SSH_AGENT_REQUIRED", "managed SSH requires a System Agent with bidirectional exec")
		case err != nil:
			if fenced := check(admission); fenced != nil {
				return fenced
			}
			return &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "the Guest Agent could not start managed SSH"}
		}
		defer stream.Close()
		if err := check(admission); err != nil {
			return err
		}
		s.managedSSHPins.Store(mid, sshManagedPin{Key: key, Execution: b.ExecutionRef(), bindingID: b.ID})
	}
	addBridgeSourceResponse(w.Header(), source)
	w.Header().Set("X-Sandbox-SSH-Host-Key", key)
	w.Header().Set("X-Sandbox-SSH-Execution-Epoch", fmt.Sprint(b.ExecutionEpoch))
	w.Header().Set("X-Sandbox-Environment-Revision", fmt.Sprintf("%d/%d", resolved.Revision.Catalog, resolved.Revision.Machine))
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol}})
	if err != nil {
		return nil
	}
	if stream != nil {
		_ = gateway.TunnelStream(r.Context(), conn, check, true, stream.Send, stream, stream.CloseWrite)
		return nil
	}
	defer conn.CloseNow()
	if err := serveSSHTerminal(r.Context(), conn, agent, resolved.Values, key, check); err != nil {
		frame := map[string]any{"type": "error", "message": err.Error()}
		if errors.Is(err, rt.ErrUnavailable) {
			frame["code"] = "RUNTIME_UNAVAILABLE"
		}
		_ = wsjson.Write(r.Context(), conn, frame)
	}
	return nil
}

// OpenSSH joins its command arguments with spaces for the account shell's -c.
// Login shells start in the home directory recorded by NSS.
const rootSSHLogin = `record=$(getent passwd 0) || exit 1
SHELL=${record##*:}; record=${record%:*}; HOME=${record##*:}
export HOME SHELL USER=root LOGNAME=root
cd "$HOME" || exit 1
exec "$SHELL" "$@"`

// Drop credentials in-place so the account shell retains the Guest PTY and
// the environment supplied for this execution.
const workspaceSSHLogin = `
account=$1
shift
exec /usr/bin/setpriv --reuid="$account" --regid="$account" --init-groups -- /bin/sh -ec '
account=$1
shift
record=$(getent passwd "$account")
SHELL=${record##*:}; record=${record%:*}; HOME=${record##*:}
export HOME SHELL USER="$account" LOGNAME="$account"
cd "$HOME"
exec "$SHELL" "$@"
' sandbox-ssh "$account" "$@"`

func serveSSHTerminal(parent context.Context, conn *websocket.Conn, agent net.Conn, env map[string]string, key string, check func(context.Context) error) error {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	conn.SetReadLimit(1 << 20)
	admission, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var spec struct {
		execRequest
		HostKey string `json:"ssh_host_key"`
	}
	if err := wsjson.Read(admission, conn, &spec); err != nil {
		return err
	}
	if spec.HostKey != "" && spec.HostKey != key {
		return registry.ErrGeneration
	}
	if len(spec.Argv) > 1024 {
		return registry.ErrInvalid
	}
	var args []string
	switch spec.User {
	case "root":
		args = []string{"/bin/sh", "-c", rootSSHLogin, "sandbox-ssh"}
	case "", systemdebian.WorkspaceUser:
		args = []string{"/bin/sh", "-ec", workspaceSSHLogin, "sandbox-ssh", systemdebian.WorkspaceUser}
	case "dev":
		args = []string{"/bin/sh", "-ec", systemdebian.EnsureDevUser + workspaceSSHLogin, "sandbox-ssh", "dev"}
	default:
		return registry.ErrInvalid
	}
	if len(spec.Argv) == 0 {
		args = append(args, "-l")
	} else {
		args = append(args, "-c", strings.Join(spec.Argv, " "))
	}
	output := execbridge.New(0, "starting")
	// StartGuest checks authorization after the agent ping, immediately before
	// submitting the command. A lost acknowledgement after this point is ambiguous.
	admitted := false
	session, err := execbridge.StartGuest(admission, agent, output, rt.ExecSessionRequest{
		TTY: spec.TTY, Interactive: true, Cols: spec.Cols, Rows: spec.Rows,
		ExecRequest: rt.ExecRequest{Command: args, Cwd: "/", Env: env},
	}, func(ctx context.Context) error {
		err := check(ctx)
		admitted = err == nil
		return err
	})
	if err != nil {
		err = guestExecError(err)
		if admitted && errors.Is(err, rt.ErrUnavailable) {
			return errors.New("the command may have started before the Guest Agent connection was lost")
		}
		return err
	}
	cancel()
	onCancel := context.AfterFunc(ctx, func() { agent.Close() })
	defer onCancel()
	if err := terminalReader(ctx, stop, conn, 0, check, func(f terminalInput) error {
		_, err := session.Apply(ctx, f)
		return err
	}); err != nil {
		return err
	}
	code, reason, err := session.Relay(func(stream string, data []byte, _ *string) error {
		if stream == "stderr" {
			return wsjson.Write(ctx, conn, map[string]any{"type": "stderr", "data_base64": data})
		}
		return conn.Write(ctx, websocket.MessageBinary, data)
	})
	if err != nil {
		return err
	}
	if reason != nil {
		return errors.New(*reason)
	}
	return wsjson.Write(ctx, conn, map[string]any{"type": "exit", "exit_code": code})
}

func (s *Server) currentManagedSSHBinding(ctx context.Context, before registry.Binding) (registry.Binding, error) {
	m, err := s.DB.GetMachine(ctx, before.MachineID)
	if err != nil {
		return registry.Binding{}, err
	}
	b := m.CurrentBinding
	if m.DeletedAt != nil || b == nil || b.ID != before.ID || b.Generation != before.Generation || b.Status != "current" ||
		b.BundleRoute() != before.BundleRoute() ||
		b.RuntimeInstanceObjectID != before.RuntimeInstanceObjectID {
		return registry.Binding{}, registry.ErrGeneration
	}
	return *b, nil
}

// Access can hold the new execution before its first observation commits.
// Both direct terminals and inetd-mode OpenSSH need the applied display name.
func (s *Server) awaitManagedSSHIdentity(ctx context.Context, admitted registry.Binding) error {
	err := s.DB.Until(ctx, admitted.MachineID, func() (bool, error) {
		m, err := s.DB.GetMachine(ctx, admitted.MachineID)
		if err != nil {
			return false, err
		}
		b := m.CurrentBinding
		if m.DeletedAt != nil || b == nil || b.ID != admitted.ID || b.ExecutionRef() != admitted.ExecutionRef() || b.PowerState != registry.PowerRunning {
			return false, registry.ErrGeneration
		}
		return lifecycle.GuestHostnameApplied(*b, m.Name), nil
	})
	if ctx.Err() != nil {
		return &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "Guest identity is not ready"}
	}
	if err != nil {
		return err
	}
	return s.RequireGuestTools(ctx, admitted)
}

func (s *Server) checkManagedSSHExecution(ctx context.Context, p auth.Principal, admitted registry.Binding, key string) error {
	if err := s.CheckAccessPrincipal(ctx, p, admitted.MachineID); err != nil {
		return err
	}
	current, err := s.currentManagedSSHBinding(ctx, admitted)
	if err != nil {
		return err
	}
	if current.ExecutionRef() != admitted.ExecutionRef() || current.PowerState != registry.PowerRunning {
		return registry.ErrGeneration
	}
	public, err := s.SSHHostPublicKey(current.MachineID)
	if err != nil {
		return err
	}
	if key == "" || public != key {
		return registry.ErrGeneration
	}
	return nil
}

func managedSSHCapability(reason, message string) error {
	return &rt.CapabilityError{Capability: managedSSHAccessCapability, Status: rt.Capability{
		Status: "unsupported", ReasonCode: reason, Message: message,
	}}
}

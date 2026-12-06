package tasks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type DaemonConfig struct {
	StateDir     string
	Socket       string
	Runner       string
	CgroupRoot   string
	LogRetention time.Duration
}

type manager struct {
	mu         sync.Mutex
	j          journal
	root       string
	runner     string
	boot       string
	probe      error
	binding    *Binding
	barrier    *Capture
	retention  time.Duration
	cancelWake chan struct{}
}

func (m *manager) wakeCancellations() {
	if m.cancelWake == nil {
		return
	}
	select {
	case m.cancelWake <- struct{}{}:
	default:
	}
}

func Serve(ctx context.Context, config DaemonConfig) error {
	if config.StateDir == "" {
		config.StateDir = DefaultStateDir
	}
	if config.Socket == "" {
		config.Socket = SocketPath
	}
	if config.Runner == "" {
		config.Runner = "/usr/local/bin/task-runner"
	}
	if config.CgroupRoot == "" {
		config.CgroupRoot = defaultCgroupRoot
	}
	if config.LogRetention == 0 {
		config.LogRetention = DefaultLogRetention
	}
	if config.LogRetention < 0 {
		return errors.New("task log retention must be positive")
	}
	if err := mkdir(filepath.Join(config.StateDir, "runs")); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(config.StateDir, "manager.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("taskd lock: %w", err)
	}
	boot, err := bootID()
	if err != nil {
		return err
	}
	m := &manager{j: journal{config.StateDir}, root: filepath.Clean(config.CgroupRoot), runner: config.Runner, boot: boot, retention: config.LogRetention, cancelWake: make(chan struct{}, 1)}
	if m.binding, err = optionalRecord[Binding](filepath.Join(config.StateDir, "binding.json")); err != nil {
		return err
	}
	if m.barrier, err = optionalRecord[Capture](m.barrierPath()); err != nil {
		return err
	}
	m.probe = probeCgroup(m.root)
	if err := mkdir(filepath.Dir(config.Socket)); err != nil {
		return err
	}
	if file, err := os.Lstat(config.Socket); err == nil {
		if file.Mode()&os.ModeSocket == 0 {
			return errors.New("taskd control path is not a socket")
		}
		if err := os.Remove(config.Socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	socket, err := net.Listen("unix", config.Socket)
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := os.Chmod(config.Socket, 0600); err != nil {
		return err
	}
	server := &http.Server{
		Handler:           http.HandlerFunc(m.serveRPC),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Second,
	}
	daemonContext, stop := context.WithCancel(ctx)
	defer stop()
	go m.reconcile(daemonContext)
	go func() {
		<-daemonContext.Done()
		drain, finish := context.WithTimeout(context.Background(), 5*time.Second)
		defer finish()
		if server.Shutdown(drain) != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(socket)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (m *manager) serveRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/rpc" {
		http.NotFound(w, r)
		return
	}
	var request Request
	if err := decode(r.Body, &request); err != nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintln(w, `{"error":{"code":"INVALID_REQUEST","message":"invalid task RPC document"}}`)
		return
	}
	m.mu.Lock()
	reply, err := m.handle(r.Context(), request)
	m.mu.Unlock()
	if err != nil {
		var failure *RPCError
		if !errors.As(err, &failure) {
			failure = &RPCError{Code: "OUTCOME_UNKNOWN", Message: err.Error()}
		}
		reply.Error = failure
	}
	w.Header().Set("Content-Type", "application/json")
	writeResponse(w, reply)
}

func rpcError(code, message string) error {
	return &RPCError{Code: code, Message: message}
}

func (m *manager) handle(ctx context.Context, request Request) (Response, error) {
	if request.Protocol != 0 && request.Protocol != ProtocolVersion {
		return Response{}, rpcError("INVALID_REQUEST", "task protocol version does not match")
	}
	if request.Method == "hello" {
		summary := Hello{Protocol: ProtocolVersion, BootID: m.boot, ManagerPID: os.Getpid(), Cgroup: m.probe == nil, Barrier: m.barrier}
		transition, err := m.readTransition()
		if err != nil {
			return Response{}, err
		}
		if transition != nil {
			summary.Transition = transition.OperationID
		}
		if m.probe != nil {
			summary.Reason = m.probe.Error()
		}
		tasks, err := m.list()
		if err != nil {
			return Response{}, err
		}
		for _, task := range tasks {
			if task.State == "unknown" {
				summary.Unknown++
			}
			if task.Terminal() {
				continue
			}
			idle := m.idleManagedPayload(task)
			if idle == nil {
				summary.Active++
			} else if idle.AutomationRunID != "" {
				summary.IdleAutomationTasks = append(summary.IdleAutomationTasks, task.ID)
			} else if idle.SessionID != "" {
				summary.IdleAgentTasks = append(summary.IdleAgentTasks, task.ID)
			}
		}
		return Response{Hello: &summary, Binding: m.binding}, nil
	}
	if request.Method == "bind" {
		return m.bind(request.Binding)
	}
	switch request.Method {
	case "adopt_live_fork", "complete_copy", "complete_recovery", "complete_managed_fork", "complete_managed_snapshot":
		return m.adopt(request)
	}
	if request.Binding == nil || m.binding == nil || *request.Binding != *m.binding {
		return Response{}, rpcError("BINDING_MISMATCH", "expected binding does not match guest")
	}
	transition, err := m.readTransition()
	if err != nil {
		return Response{}, err
	}
	if transition != nil && request.Method != "list" && request.Method != "status" && request.Method != "output" {
		return Response{}, rpcError("BINDING_MISMATCH", "a guest binding transition is pending")
	}
	switch request.Method {
	case "start":
		return m.start(ctx, request)
	case "list":
		tasks, err := m.list()
		return Response{Tasks: tasks}, err
	case "status", "output", "cancel":
		return m.taskRPC(ctx, request, 10*time.Second, &m.mu)
	case "prepare_copy", "prepare_recovery_capture", "prepare_managed_fork", "prepare_managed_snapshot":
		return m.prepareCapture(request)
	case "finish_capture":
		return m.finishCapture(request)
	default:
		return Response{}, rpcError("INVALID_REQUEST", "unknown task RPC method")
	}
}

func validBinding(b *Binding) bool {
	return b != nil && b.Generation > 0 && identifier.MatchString(b.MachineID) &&
		identifier.MatchString(b.Namespace) && len(b.Nonce) > 0 && len(b.Nonce) <= 256
}

func (m *manager) bind(binding *Binding) (Response, error) {
	if !validBinding(binding) {
		return Response{}, rpcError("INVALID_REQUEST", "invalid guest binding")
	}
	if m.binding != nil {
		if *m.binding == *binding {
			return Response{Binding: m.binding}, nil
		}
		return Response{}, rpcError("BINDING_MISMATCH", "guest already has a binding")
	}
	if err := m.setBinding(*binding); err != nil {
		return Response{}, err
	}
	return Response{Binding: m.binding}, nil
}

func (m *manager) setBinding(binding Binding) error {
	if err := mkdir(m.j.indices(binding.Namespace)); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(m.j.root, "binding.json"), binding); err != nil {
		return err
	}
	m.binding = &binding
	m.wakeCancellations()
	return nil
}

func (m *manager) start(ctx context.Context, r Request) (Response, error) {
	if r.Spec == nil || !identifier.MatchString(r.TaskID) || r.StartToken == "" || len(r.StartToken) > 512 {
		return Response{}, rpcError("INVALID_REQUEST", "start requires a task ID, token, and spec")
	}
	if err := validateManagedPayload(r.ManagedPayload, *r.Spec); err != nil {
		return Response{}, err
	}
	spec, err := normalize(*r.Spec)
	if err != nil {
		return Response{}, rpcError("INVALID_REQUEST", err.Error())
	}
	specHash, err := HashSpec(spec)
	if err != nil {
		return Response{}, err
	}
	if r.SpecHash != "" && r.SpecHash != specHash {
		return Response{}, rpcError("INVALID_REQUEST", "task spec hash does not match")
	}
	namespace := m.binding.Namespace
	runID := deriveID("run_", namespace, r.StartToken)
	var record taskRequest
	requestPath := m.j.run(runID, "request.json")
	if err := readJSON(requestPath, &record); err == nil {
		if record.Binding != *m.binding || record.SpecHash != specHash || record.StartToken != r.StartToken || !sameManagedPayload(record.ManagedPayload, r.ManagedPayload) {
			return Response{Task: nil}, rpcError("IDEMPOTENCY_CONFLICT", "start token is already used with a different spec")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Response{}, err
	} else {
		var existing taskIndex
		if err := readJSON(m.j.index(namespace, r.TaskID), &existing); err == nil {
			return Response{}, rpcError("IDEMPOTENCY_CONFLICT", "task ID is already used")
		} else if !errors.Is(err, os.ErrNotExist) {
			return Response{}, err
		}
		if err := m.startGate(); err != nil {
			return Response{}, err
		}
		if _, err := guestUser(spec.User); err != nil {
			return Response{}, rpcError("INVALID_REQUEST", "requested Guest user is unavailable")
		}
		allocated, err := m.j.reclaimOutput(m.boot, m.retention, spec.OutputLimit)
		if err != nil {
			return Response{}, err
		}
		free, err := diskAvailable(m.j.root)
		if err != nil {
			return Response{}, err
		}
		if free < minimumFreeSpace+spec.OutputLimit || allocated+spec.OutputLimit > guestOutputLimit {
			return Response{}, rpcError("TASK_STORAGE_LIMIT", "insufficient guest storage for requested task output")
		}
		record = taskRequest{ManagedPayload: r.ManagedPayload, ID: r.TaskID, RunID: runID, Binding: *m.binding, StartToken: r.StartToken, SpecHash: specHash, Spec: spec, CreatedAt: time.Now().UTC(), BootID: m.boot}
		for _, path := range []string{m.j.run(runID), m.j.run(runID, "stdout"), m.j.run(runID, "stderr")} {
			if err := mkdir(path); err != nil {
				return Response{}, err
			}
		}
		if err := writeJSON(requestPath, record); err != nil {
			return Response{}, err
		}
	}
	index := taskIndex{ID: record.ID, RunID: runID, StartToken: record.StartToken, SpecHash: record.SpecHash}
	var existing taskIndex
	if err := readJSON(m.j.index(namespace, index.ID), &existing); errors.Is(err, os.ErrNotExist) {
		if err := writeJSON(m.j.run(runID, "owner.json"), taskOwner{Binding: *m.binding, TaskID: index.ID}); err != nil {
			return Response{}, err
		}
		if err := writeJSON(m.j.index(namespace, index.ID), index); err != nil {
			return Response{}, err
		}
	} else if err != nil {
		return Response{}, err
	} else if existing != index {
		return Response{}, rpcError("IDEMPOTENCY_CONFLICT", "task ID is already used")
	}
	dispatchPath := m.j.run(runID, "dispatch.json")
	var dispatch taskRequest
	if err := readJSON(dispatchPath, &dispatch); errors.Is(err, os.ErrNotExist) && record.BootID == m.boot {
		if err := m.startGate(); err != nil {
			return Response{}, err
		}
		dispatch = record
		dispatch.CreatedAt = time.Now().UTC()
		if err := writeJSON(dispatchPath, dispatch); err != nil {
			return Response{}, err
		}
		cmd := exec.Command(m.runner, "run", m.j.root, runID, m.root)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return Response{}, fmt.Errorf("runner dispatch pending verification: %w", err)
		}
		go func() {
			if err := cmd.Wait(); err != nil {
				slog.Warn("task runner exited without success", "run_id", runID, "error", err)
			}
		}()
		r.AfterState = "starting"
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Response{}, err
	}
	r.Method, r.TaskID = "status", index.ID
	return m.taskRPC(ctx, r, 2*time.Second, nil)
}

func (m *manager) startGate() error {
	if m.barrier != nil {
		return rpcError("TASK_CAPTURE_PENDING", "task starts are closed for a capture operation")
	}
	if m.probe != nil {
		return rpcError("GUEST_MANAGEMENT_UNAVAILABLE", m.probe.Error())
	}
	return nil
}

func (m *manager) list() ([]Task, error) {
	if m.binding == nil {
		return []Task{}, nil
	}
	indices, err := m.j.taskIndices(m.binding.Namespace)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(indices))
	for _, index := range indices {
		t, err := m.inspect(*m.binding, index)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func (m *manager) taskRPC(ctx context.Context, request Request, timeout time.Duration, readLock *sync.Mutex) (Response, error) {
	if !identifier.MatchString(request.TaskID) {
		return Response{}, rpcError("INVALID_REQUEST", "invalid task ID")
	}
	index, err := m.j.readIndex(m.binding.Namespace, request.TaskID)
	if errors.Is(err, os.ErrNotExist) {
		return Response{}, rpcError("NOT_FOUND", "task is not in the current namespace")
	}
	if err != nil {
		return Response{}, err
	}
	paths := []string{m.j.root, m.j.run(index.RunID)}
	if request.Method == "output" {
		request.Stream = cmp.Or(request.Stream, "stdout")
		request.Limit = cmp.Or(request.Limit, 64<<10)
		if (request.Stream != "stdout" && request.Stream != "stderr") || request.Offset < 0 || request.Limit < 1 || request.Limit > 512<<10 {
			return Response{}, rpcError("INVALID_REQUEST", "invalid output stream, offset, or limit")
		}
		paths = append(paths, m.j.run(index.RunID, request.Stream))
	}
	var reply Response
	err = waitJournal(ctx, timeout, readLock, paths, func() (bool, error) {
		if *m.binding != *request.Binding {
			return false, rpcError("BINDING_MISMATCH", "guest binding changed during read")
		}
		t, err := m.inspect(*m.binding, index)
		if err != nil {
			return false, err
		}
		switch request.Method {
		case "status":
			reply.Task = &t
			return t.Terminal() || t.State != request.AfterState, nil
		case "output":
			o, err := m.j.readOutput(t, request.Stream, request.Offset, request.Limit)
			reply.Output = &o
			return !request.Wait || o.Complete || o.Next != request.Offset, err
		default:
			reply, err = m.cancel(request, index, t)
			return true, err
		}
	})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = nil
	}
	return reply, err
}

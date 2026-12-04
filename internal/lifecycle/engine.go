// Package lifecycle owns dispatch and observation of durable operations.
package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/managedoverlay"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/tasks"
	"sandbox-platform/internal/templates"
)

type Engine struct {
	ManagedOverlay        *managedoverlay.Controller
	GuestTools            GuestTools
	ReconcileSpecs        func(context.Context, time.Time)
	ReconcileWorkerLeases func(context.Context, registry.Binding, workerclient.LifecycleControl)
	ReleaseDesktopLeases  func(context.Context)
	collectorSession      string
	DB                    *registry.Store
	runtimes              *rt.Resolver
	Config                config.Config
	mu                    sync.Mutex
	holds                 map[string]int
	waiters               map[string]int
	activeAccess          int
	workers               sync.WaitGroup
	connectionClosers     chan struct{}
	warmPoolWake          chan struct{}
	warmPoolRetries       sync.Map // WarmPoolProfile -> *warmPoolRetry. Only the reconciler mutates entries.
	guestToolsAttempts    sync.Map // guestToolsKey -> *guestToolsAttempt.
	activityMu            sync.Mutex
	sshPublicKeys         sync.Map
	connectionActivity    map[string]int64
	Recover               map[string]func(context.Context, *Job) error
	Extra                 map[string]func(context.Context, *Job) error

	CopyAutomationDescription func(context.Context, *sql.Tx, string, string, string) error
	PrepareForkCredentials    func(context.Context, string, registry.Binding, rt.ExecutionRef) error
}

func New(db *registry.Store, r *rt.Resolver, c config.Config) *Engine {
	return &Engine{
		DB:                db,
		runtimes:          r,
		Config:            c,
		holds:             map[string]int{},
		waiters:           map[string]int{},
		connectionClosers: make(chan struct{}, 32),
		warmPoolWake:      make(chan struct{}, 1),
		Recover:           map[string]func(context.Context, *Job) error{},
		Extra:             map[string]func(context.Context, *Job) error{},
	}
}

func (e *Engine) OfficialRuntime() rt.Adapter { return e.runtimes.Official() }

func bindingRuntime(b registry.Binding) rt.BindingRuntime {
	return rt.BindingRuntime{
		BundleRoute:   b.BundleRoute(),
		ObjectID:      b.RuntimeInstanceObjectID,
		IncarnationID: b.IncarnationID,
		Epoch:         b.ExecutionEpoch,
	}
}

func (e *Engine) ForBinding(b registry.Binding) (rt.Adapter, error) {
	if e.runtimes == nil {
		return nil, errors.New("runtime resolver unavailable")
	}
	return e.runtimes.ForBinding(bindingRuntime(b))
}

func (e *Engine) AdmitRuntime(route rt.BundleRoute, kind string) error {
	return e.runtimes.Admit(route, kind)
}

type Placement struct {
	Mode     string `json:"mode"`
	WorkerID string `json:"worker_id,omitempty"`
}

type Create struct {
	ColdStart         bool                       `json:"cold_start,omitempty"`
	Placement         *Placement                 `json:"placement,omitempty"`
	LifecyclePolicy   json.RawMessage            `json:"lifecycle_policy,omitempty"`
	Environment       *environment.Configuration `json:"environment,omitempty"`
	Name              string                     `json:"name"`
	TemplateID        string                     `json:"template_id"`
	RuntimeInstanceID string                     `json:"runtime_instance_id,omitempty"`
	BootMode          rt.BootMode                `json:"boot_mode,omitempty"`
	MemoryForkProfile string                     `json:"memory_fork_profile,omitempty"`
	LiveComputeGrowth bool                       `json:"live_compute_growth,omitempty"`
	Network           *rt.LaunchNetwork          `json:"network,omitempty"`
	Isolated          *bool                      `json:"isolated,omitempty"`
	Resources         struct {
		CPUs    uint8  `json:"cpu_count"`
		Memory  uint32 `json:"memory_mib"`
		Storage uint64 `json:"storage_gib,omitempty"`
		Overlay uint64 `json:"overlay_gib,omitempty"`
	} `json:"resources"`
	IdlePolicy *IdlePolicy `json:"idle_policy,omitempty"`
	Start      bool        `json:"start"`

	VolumeAttachments []rt.CreateVolumeAttachment `json:"volume_attachments,omitempty"`
	forkBootDisks     []rt.LaunchDisk
}
type IdlePolicy struct {
	Enabled bool `json:"enabled"`
	Timeout int  `json:"timeout_seconds"`
}
type Action struct {
	ExpectedPowerState registry.PowerState `json:"expected_power_state,omitempty"`
	ExpectedGeneration int64               `json:"expected_generation"`
	Reason             string              `json:"reason,omitempty"`
	AllowActive        bool                `json:"allow_active_tasks,omitempty"`
	CancelTasks        bool                `json:"cancel_tasks,omitempty"`
}
type Intent struct {
	WarmAdmission     *registry.WarmAdmission         `json:"warm_admission,omitempty"`
	DormantFork       *dormantForkIntent              `json:"dormant_fork,omitempty"`
	CreateVolumes     *createVolumeIntent             `json:"create_volumes,omitempty"`
	WarmFork          *warmChild                      `json:"warm_fork,omitempty"`
	BootEnvironment   *bootEnvironmentIntent          `json:"boot_environment,omitempty"`
	SelfStopped       bool                            `json:"guest_self_stop_confirmed,omitempty"`
	DeleteWoke        bool                            `json:"delete_wake_confirmed,omitempty"`
	RebootStopped     bool                            `json:"reboot_stop_confirmed,omitempty"`
	RebootSource      *rt.Identity                    `json:"reboot_legacy_source,omitempty"`
	SourceTaskBinding *tasks.Binding                  `json:"source_task_binding,omitempty"`
	TaskCredentialID  string                          `json:"task_credential_id,omitempty"`
	TaskAcceptedPower registry.PowerState             `json:"task_accepted_power,omitempty"`
	TaskExecution     *rt.ExecutionRef                `json:"task_execution,omitempty"`
	Retirement        *systemRetirement               `json:"retirement,omitempty"`
	Native            *rt.NativeSubmission            `json:"native,omitempty"`
	Launch            *rt.LaunchSubmission            `json:"launch,omitempty"`
	DiskBackup        *rt.DiskBackupReceipt           `json:"disk_backup,omitempty"`
	Volume            *rt.VolumeMutation              `json:"volume,omitempty"`
	Fork              *nativeForkIntent               `json:"fork,omitempty"`
	StatePoint        *rt.StatePointSubmission        `json:"statepoint,omitempty"`
	CaptureConfig     *snapshots.CaptureConfiguration `json:"capture_configuration,omitempty"`
	Stage             string                          `json:"stage"`
	Name              string                          `json:"runtime_name"`
	Source            string                          `json:"source,omitempty"`
	Target            string                          `json:"expected_state,omitempty"`
	PauseID           string                          `json:"pause_id,omitempty"`
	BindingID         string                          `json:"binding_id"`
	WorkloadFailure   *workloadStartFailure           `json:"workload_failure,omitempty"`

	VMJobDefinitions        json.RawMessage           `json:"vm_automation_definitions,omitempty"`
	VMJobDefinitionCount    int                       `json:"vm_automation_definition_count,omitempty"`
	ManagedSnapshot         *managedAutomationCapture `json:"managed_automation_snapshot,omitempty"`
	SnapshotCancelRequested bool                      `json:"snapshot_cancel_requested,omitempty"`
	SnapshotSendAttempted   bool                      `json:"snapshot_send_attempted,omitempty"`
	SnapshotSourceThawed    bool                      `json:"snapshot_source_thawed,omitempty"`
	SnapshotRefusal         *Failure                  `json:"snapshot_refusal,omitempty"`
}

type workloadStartFailure struct {
	Identity *rt.Identity `json:"identity"`
	Message  string       `json:"message"`
}

func JSON(v any) json.RawMessage {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}
func Evidence(o rt.Observation) registry.Observation {
	status := "not_ready"
	if o.State == "running" && o.Identity.Complete() {
		status = "ready"
	}
	x := registry.Observation{ObservedState: o.State, NativeState: o.RawState, Availability: status, Ports: JSON(o.Ports), StateReason: JSON(o.StateReason), ObservedAt: &o.ObservedAt}
	if o.Identity != nil {
		x.RuntimeIdentity = JSON(o.Identity)
	}
	return x
}
func GuestBinding(b registry.Binding) *tasks.Binding {
	return &tasks.Binding{MachineID: b.MachineID, Generation: b.Generation, Namespace: b.TaskNamespace, Nonce: b.ID}
}
func (e *Engine) Call(ctx context.Context, b registry.Binding, req tasks.Request) (tasks.Response, error) {
	adapter, err := e.ForBinding(b)
	if err != nil {
		return tasks.Response{}, err
	}
	if req.Binding == nil {
		req.Binding = GuestBinding(b)
	}
	return tasks.Call(ctx, func(ctx context.Context, argv []string, in []byte) ([]byte, error) {
		request := rt.ExecRequest{Command: argv, Stdin: string(in), TimeoutSeconds: 30}
		var res rt.ExecResult
		var err error
		if bindingRuntime(b).Legacy() {
			res, err = adapter.Exec(ctx, b.RuntimeName, request)
		} else if control, ok := adapter.(rt.NativeGuestControl); ok {
			res, err = control.GuestExec(ctx, b.ExecutionRef(), request)
		} else {
			return nil, rt.ErrUnsupported
		}
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("taskctl exited %d", res.ExitCode)
		}
		return res.Stdout, nil
	}, req)
}
func readyRuntime(ctx context.Context, adapter rt.Adapter) error {
	return adapter.Ready(ctx)
}

// Run keeps work independent of request lifetimes. Freshly dispatched calls are
// observed after a crash; a dispatch intent is never used as permission to retry.
func (e *Engine) Run(ctx context.Context) {
	defer e.workers.Wait()
	e.workers.Go(func() { e.monitor(ctx) })
	e.workers.Go(func() { e.recoverConnections(ctx) })
	e.workers.Go(func() { e.runWarmPool(ctx) })
	if e.GuestTools != nil {
		e.workers.Go(func() { e.runGuestTools(ctx) })
	}
	// A dirty bit hands a commit racing a worker's last read back to that worker.
	var lock sync.Mutex
	active := map[string]bool{}
	run := func(id string) {
		lock.Lock()
		defer lock.Unlock()
		if _, exists := active[id]; exists {
			active[id] = true
			return
		}
		active[id] = false
		e.workers.Go(func() {
			var retry time.Duration
			for {
				more, err := e.operationStep(ctx, id, &retry)
				if err != nil && ctx.Err() == nil {
					slog.Debug("operation suspended", "operation_id", id, "error", err)
				}
				lock.Lock()
				dirty := (more || active[id]) && ctx.Err() == nil
				if dirty {
					active[id] = false
				} else {
					delete(active, id)
				}
				lock.Unlock()
				if !dirty {
					return
				}
			}
		})
	}
	e.DB.OnOperationCommitted(run)
	defer e.DB.OnOperationCommitted(nil)
	ops, err := e.DB.ListPending(ctx)
	if err != nil {
		slog.Error("replay pending operations", "error", err)
		return
	}
	for _, op := range ops {
		if op.State != registry.RecoveryRequired {
			run(op.ID)
		}
	}
	<-ctx.Done()
}

type Job struct {
	*Engine
	Runtime rt.Adapter
	Op      registry.Operation
	Binding registry.Binding
	Intent  Intent
	Written bool
}

func (j *Job) transition(ctx context.Context, r registry.TransitionRequest) error {
	r.ExpectedVersion = j.Op.Version
	op, err := j.DB.Transition(ctx, j.Op.ID, r)
	if err != nil {
		return err
	}
	j.Op = op
	if p, ok := ctx.Value(operationWaitKey{}).(*pendingOperation); ok && p.publish != nil {
		probe := func(machine string, x *registry.Observation) {
			if x != nil && x.Native != nil && x.Native.PowerState == registry.PowerRunning && x.GuestManagementStatus != "ready" {
				p.publish(machine, x.Native.Execution)
			}
		}
		probe(op.MachineID, r.Observation)
		for _, child := range r.ForkChildren {
			probe(op.Children[child.Ordinal].MachineID, child.Observation)
		}
	}
	return nil
}
func (j *Job) Stage(ctx context.Context, stage, target string) error {
	return j.StageApply(ctx, stage, target, nil)
}

// StageApply commits related state and the outgoing intent before the RPC.
func (j *Job) StageApply(ctx context.Context, stage, target string, apply func(context.Context, *sql.Tx) error) error {
	j.Intent.Stage = stage
	j.Intent.Target = target
	state := registry.Dispatching
	if j.Op.State == registry.Observing {
		state = registry.Observing
	}
	return j.transition(ctx, registry.TransitionRequest{State: state, Stage: stage, Dispatch: JSON(j.Intent), MaxHeavy: j.Config.Lifecycle.Heavy, Apply: apply})
}
func (j *Job) Done(ctx context.Context, r registry.TransitionRequest) error {
	return j.finish(ctx, registry.Succeeded, r)
}

// Failed records a settled failure with the observed effect and any receipts.
func (j *Job) Failed(ctx context.Context, r registry.TransitionRequest) error {
	return j.finish(ctx, registry.Failed, r)
}

func (j *Job) finish(ctx context.Context, state string, r registry.TransitionRequest) error {
	if j.Op.State != registry.Observing {
		if err := j.transition(ctx, registry.TransitionRequest{State: registry.Observing, Stage: "verify", Effect: r.Effect}); err != nil {
			return err
		}
	}
	r.State = state
	r.Stage = "completed"
	if r.Result == nil {
		r.Result = JSON(map[string]string{"machine_id": j.Op.MachineID})
	}
	err := j.transition(ctx, r)
	if err == nil && j.Intent.BootEnvironment != nil {
		j.releaseBootEnvironment()
	}
	return err
}
func operationFailureCode(err error) string {
	if errors.Is(err, rt.ErrResourcePressure) {
		return "RESOURCE_PRESSURE"
	}
	code := "PRECONDITION_FAILED"
	var re *rt.Error
	if errors.As(err, &re) {
		code = re.Code
	}
	var capability *rt.CapabilityError
	if errors.As(err, &capability) {
		code = "CAPABILITY_UNKNOWN"
		if capability.Status.Status == "unsupported" {
			code = "CAPABILITY_UNSUPPORTED"
		}
	}
	var ge *tasks.RPCError
	if errors.As(err, &ge) {
		code = ge.Code
	}
	var pe *Failure
	if errors.As(err, &pe) {
		code = pe.Code
	}
	return code
}

func (j *Job) fail(ctx context.Context, err error) error {
	unknown := errors.Is(err, rt.ErrUncertain) || j.Written
	effect := registry.EffectNone
	if j.Intent.SelfStopped || j.Intent.DeleteWoke || j.Intent.RebootStopped || j.Intent.DiskBackup != nil {
		effect = registry.EffectPartial
	}
	fault := map[string]string{"code": operationFailureCode(err), "message": err.Error()}
	if !unknown && errors.Is(err, rt.ErrResourcePressure) {
		fault["retry"] = "after_precondition"
	}
	if errors.Is(err, rt.ErrVolumeRequiresStopped) {
		fault["reason_code"] = "REQUIRES_STOPPED"
	}
	detail := JSON(fault)
	if unknown {
		return j.transition(ctx, registry.TransitionRequest{State: registry.RecoveryRequired, Stage: "verify", Effect: registry.EffectUnknown, Error: detail})
	}
	if j.Op.State != registry.Observing {
		if er := j.transition(ctx, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); er != nil {
			return er
		}
	}
	err = j.transition(ctx, registry.TransitionRequest{State: registry.Failed, Stage: "completed", Effect: effect, Error: detail})
	if err == nil && j.Intent.BootEnvironment != nil {
		j.releaseBootEnvironment()
	}
	return err
}

type Failure struct{ Code, Message string }

func (e *Failure) Error() string { return e.Message }
func (e *Engine) checkOperationControl(ctx context.Context, op registry.Operation) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		return err
	}
	if ctl.Maintenance {
		return registry.ErrMaintenance
	}
	if ctl.ControlEpoch != op.ControlEpoch {
		return registry.ErrControlEpoch
	}
	return nil
}

func (e *Engine) drive(parent context.Context, op registry.Operation) error {
	if op.State == registry.Queued && op.Stage == registry.GuestSelfDeleteReceiptPending {
		return nil
	}
	ctx := parent
	if !registry.IsSnapshotTransfer(op.Kind) && op.Kind != rt.MigrateMachine {
		bounded, cancel := context.WithTimeout(parent, 15*time.Minute)
		defer cancel()
		ctx = bounded
	}
	if err := e.checkOperationControl(ctx, op); err != nil {
		return err
	}
	if op.Kind == rt.MigrateMachine {
		return e.driveMigrationStep(ctx, op)
	}
	var err error
	j := &Job{Engine: e, Op: op, Intent: Intent{Name: op.RuntimeName, BindingID: op.BindingID}}
	if op.BindingID != "" {
		j.Binding, err = e.DB.GetBinding(ctx, op.BindingID)
		if err != nil {
			return err
		}
		if j.Binding.BundleRoute().Key() != op.BundleRoute().Key() {
			return fmt.Errorf("%w: operation and binding Worker routes differ", registry.ErrConflict)
		}
	} else {
		j.Binding.WorkerID = op.WorkerID
		j.Binding.RuntimeInstanceID = op.RuntimeInstanceID
		j.Binding.RuntimeBundleID = op.RuntimeBundleID
		j.Binding.LocalInstanceID = op.LocalInstanceID
	}
	if op.State != registry.Queued || len(op.Dispatch) > 0 && (op.Kind == "task_start" || op.Kind == "task_cancel") {
		if err = json.Unmarshal(op.Dispatch, &j.Intent); err != nil {
			return err
		}
	}
	if (op.Kind == "start" || op.Kind == rt.Wake) && (op.State == registry.Queued || j.Intent.Stage == "preflight") {
		var action Action
		if err := json.Unmarshal(op.Request, &action); err != nil {
			return err
		}
		if action.ExpectedPowerState != "" {
			if err := registry.RequirePowerState(&j.Binding, action.ExpectedPowerState); err != nil {
				return j.fail(ctx, &Failure{"STATE_CONFLICT", err.Error()})
			}
		}
	}
	// Archive transfers reconcile their durable storage attempt independently
	// of a running or even extant source machine.
	if registry.IsSnapshotTransfer(op.Kind) {
		if fn := e.Extra[op.Kind]; fn != nil {
			return fn(ctx, j)
		}
		return rt.ErrUnsupported
	}
	if op.Kind == rt.BucketStorageOperation || op.Kind == rt.DiskBackupOperation {
		if run := e.Extra[op.Kind]; run != nil {
			return run(ctx, j)
		}
		return rt.ErrUnsupported
	}
	j.Runtime, err = e.ForBinding(j.Binding)
	if op.Kind == "reboot" {
		return j.driveReboot(ctx, err)
	}
	if op.Kind == "delete" && !bindingRuntime(j.Binding).Legacy() {
		return j.driveSystemDelete(ctx, err)
	}
	if rt.ManagedStatePoint(op.Kind) || (op.Kind == "start" && (j.Binding.PowerState == registry.PowerHibernated || j.Intent.StatePoint != nil)) {
		return j.driveStatePoint(ctx, err)
	}
	if op.Kind == "sync_keys" && !bindingRuntime(j.Binding).Legacy() {
		return j.driveNativeSSH(ctx, err)
	}
	if rt.IsNativeFork(op.Kind) {
		return j.driveNativeFork(ctx, err)
	}
	if op.Kind == "create" {
		var request Create
		if err := json.Unmarshal(op.Request, &request); err != nil {
			return err
		}
		if request.BootMode == rt.BootSystem {
			return j.driveSystemLaunch(ctx, request, err)
		}
	}
	if op.Kind == "start" && !bindingRuntime(j.Binding).Legacy() {
		machine, loadErr := e.DB.GetMachine(ctx, op.MachineID)
		if loadErr != nil {
			return loadErr
		}
		request, loadErr := storedSystemLaunch(machine.Spec)
		if loadErr != nil {
			return loadErr
		}
		if request.BootMode == rt.BootSystem {
			request.Name = machine.Name
			return j.driveSystemLaunch(ctx, request, err)
		}
	}
	if err == nil {
		err = e.AdmitRuntime(bindingRuntime(j.Binding).BundleRoute, op.Kind)
	}
	dispatched := op.State != registry.Queued && j.Intent.Stage != "preflight"
	if err != nil {
		if op.State == registry.Queued {
			if stageErr := j.Stage(ctx, "preflight", ""); stageErr != nil {
				return stageErr
			}
		}
		j.Written = dispatched
		return j.fail(ctx, err)
	}
	if err = readyRuntime(ctx, j.Runtime); err != nil {
		return err
	}
	native, hasNative := j.Runtime.(rt.NativeControl)
	useNative := hasNative && !bindingRuntime(j.Binding).Legacy() && rt.NativePowerCapability(op.Kind) != ""
	configReplay := dispatched && op.Kind == "configure" && (j.Intent.Stage == "apply_lifecycle_policy" || j.Intent.Stage == "managed_resource_cpu_limit" || j.Intent.Stage == "managed_resources" || j.Intent.Stage == "managed_resource_boot" || j.Intent.Stage == "egress_allowlist")
	if dispatched && !configReplay {
		if useNative {
			return j.reconcileNative(ctx, native)
		}
		return j.reconcile(ctx)
	}
	if !configReplay {
		if err = j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
	}
	if useNative {
		err = j.nativePower(ctx, native)
	} else if fn := e.Extra[op.Kind]; fn != nil {
		err = fn(ctx, j)
	} else {
		err = j.power(ctx)
	}
	if err == nil || parent.Err() != nil {
		return err
	}
	if useNative && (j.Intent.Native == nil || op.Kind == "stop") && errors.Is(err, rt.ErrUnavailable) {
		// The preflight has issued no operation. A restarted Worker may need
		// another observation before the original intent can be dispatched.
		return err
	}
	if errors.Is(err, registry.ErrOperationState) || errors.Is(err, registry.ErrHeavyBusy) {
		return err
	}
	return j.fail(parent, err)
}

func (j *Job) prepareDispatch(ctx context.Context) error {
	if err := j.Stage(ctx, "preflight", ""); err != nil {
		return err
	}
	return j.checkDispatchPreconditions(ctx)
}

func (j *Job) failBeforeDispatch(ctx context.Context, failure error) error {
	if j.Op.State == registry.Queued {
		if err := j.Stage(ctx, "preflight", ""); err != nil {
			return err
		}
	}
	return j.fail(ctx, failure)
}

func (j *Job) checkDispatchPreconditions(ctx context.Context) error {
	if err := j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
		if errors.Is(err, registry.ErrGuestAuthorityRevoked) {
			return j.failBeforeDispatch(ctx, &Failure{"PERMISSION_DENIED", err.Error()})
		}
		return err
	}
	if !j.Op.Heavy {
		return nil
	}
	var s syscall.Statfs_t
	if err := syscall.Statfs(j.Config.StateDir, &s); err != nil {
		return j.failBeforeDispatch(ctx, err)
	}
	if s.Bavail*uint64(s.Bsize) < j.Config.Storage.MinBytes || s.Blocks > 0 && 100*s.Bavail/s.Blocks < uint64(j.Config.Storage.MinPercent) {
		return j.failBeforeDispatch(ctx, &Failure{"DISK_LOW", "insufficient free space for heavy operation"})
	}
	return nil
}

// CheckSameRuntime protects operations whose native source and target must live
// in the same runtime instance and use the same bundle.
func (j *Job) CheckSameRuntime(source registry.Binding) error {
	if _, err := j.ForBinding(source); err != nil {
		return err
	}
	if source.BundleRoute().Key() != j.Binding.BundleRoute().Key() {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "source and target use different Worker routes or bundles"}
	}
	return nil
}

func (j *Job) labels() map[string]string {
	return map[string]string{"platform.machine": j.Op.MachineID, "platform.binding": j.Binding.ID, "platform.spec": j.Binding.SpecHash}
}
func (j *Job) matches(o rt.Observation) bool {
	for k, v := range j.labels() {
		if o.Labels[k] != v {
			return false
		}
	}
	return true
}
func (j *Job) loadOwned(ctx context.Context) (rt.Observation, error) {
	o, err := j.Runtime.Observe(ctx, j.Op.RuntimeName)
	if err != nil {
		return o, err
	}
	if !j.matches(o) {
		return o, &Failure{"RECOVERY_REQUIRED", "runtime ownership labels differ from current binding"}
	}
	return o, nil
}

func (j *Job) start(ctx context.Context, name string) error {
	receipt, err := j.Runtime.Start(ctx, name)
	if err != nil {
		return err
	}
	j.Written = true
	o := receipt.Observation
	if o.WorkloadError == nil {
		return nil
	}
	message := *o.WorkloadError
	if message == "" {
		message = "runtime reported that the image workload failed to start"
	}
	j.Intent.WorkloadFailure = &workloadStartFailure{Identity: o.Identity, Message: message}
	// The Start response can be the only source of this error.
	return j.Stage(ctx, j.Intent.Stage, j.Intent.Target)
}

func (j *Job) workloadError(o rt.Observation) (*string, error) {
	if failure := j.Intent.WorkloadFailure; failure != nil {
		if o.State != rt.StateRunning || !o.Identity.Equal(failure.Identity) {
			return nil, errors.New("workload start receipt does not match the running execution")
		}
		return &failure.Message, nil
	}
	if j.Intent.Stage == "start" || (j.Intent.Stage == "task_wake" && j.Intent.PauseID == "") {
		cleared := ""
		return &cleared, nil
	}
	return nil, nil
}

func (j *Job) power(ctx context.Context) error {
	op := j.Op
	if op.Kind == "sync_keys" {
		return j.updateSSH(ctx)
	}
	name := op.RuntimeName
	if op.Kind == "create" {
		var req Create
		if err := json.Unmarshal(op.Request, &req); err != nil {
			return err
		}
		tpl, err := j.DB.GetTemplate(ctx, req.TemplateID)
		if err != nil {
			return err
		}
		if err = templates.VerifyLocal(j.Config.Runtime.LocalImageDir, tpl); err != nil {
			return err
		}
		var spec struct {
			LocalImage string   `json:"local_image"`
			Command    []string `json:"command"`
		}
		if err = json.Unmarshal(tpl.Spec, &spec); err != nil {
			return err
		}
		r := rt.CreateRequest{Name: name, Image: tpl.ImageDigest, LocalImage: spec.LocalImage, Command: spec.Command, CPUs: req.Resources.CPUs, MemoryMB: req.Resources.Memory, StorageGB: req.Resources.Storage, OverlayGB: req.Resources.Overlay, Labels: j.labels()}
		if r.LocalImage != "" {
			r.Image = ""
		}
		if err = j.Stage(ctx, "create", "created"); err != nil {
			return err
		}
		if _, err = j.Runtime.Create(ctx, r); err != nil {
			return err
		}
		j.Written = true
		if req.Start {
			if err = j.Stage(ctx, "start", "running"); err != nil {
				return err
			}
			if err = j.start(ctx, name); err != nil {
				return err
			}
		}
		return j.verify(ctx)
	}
	if op.Kind == "fork" {
		src, err := j.DB.GetMachine(ctx, op.SourceMachineID)
		if err != nil {
			return err
		}
		if src.CurrentBinding == nil {
			return registry.ErrGeneration
		}
		if err := j.CheckSameRuntime(*src.CurrentBinding); err != nil {
			return err
		}
		o, err := j.Runtime.Observe(ctx, src.CurrentBinding.RuntimeName)
		if err != nil {
			return err
		}
		if o.Labels["platform.binding"] != src.CurrentBinding.ID || o.State != "running" || !o.Branchable {
			return &Failure{"PROFILE_UNSUPPORTED", "source must be a running branchable owned machine"}
		}
		j.Intent.Source = src.CurrentBinding.RuntimeName
		if err = j.Stage(ctx, "branch", "running"); err != nil {
			return err
		}
		if _, err = j.Runtime.Fork(ctx, j.Intent.Source, rt.ForkRequest{Name: name, Branchable: true, Ports: []rt.Port{}, Labels: j.labels()}); err != nil {
			return err
		}
		j.Written = true
		return j.verify(ctx)
	}
	o, err := j.loadOwned(ctx)
	if err != nil {
		return err
	}
	action := op.Kind
	if action == "idle_pause" {
		action = "pause"
		m, err := j.DB.GetMachine(ctx, op.MachineID)
		if err != nil {
			return err
		}
		var prev struct {
			At *time.Time `json:"last_user_activity_at"`
		}
		if err = json.Unmarshal(op.Request, &prev); err != nil {
			return err
		}
		if m.LastUserActivityAt == nil || prev.At == nil || !m.LastUserActivityAt.Equal(*prev.At) || m.KeepRunning || m.CurrentBinding.GuestManagementStatus != "ready" {
			return &Failure{"ACTIVE_ACTIVITY", "idle criteria changed"}
		}
	}
	if action == "wake" {
		switch o.State {
		case "running":
			if !o.Identity.Complete() {
				return &Failure{"RECOVERY_REQUIRED", "runtime execution identity unavailable"}
			}
			x := Evidence(o)
			return j.Done(ctx, registry.TransitionRequest{Observation: &x, Effect: registry.EffectNone})
		case "paused":
			if o.PressurePaused() {
				return &Failure{"RESOURCE_EXHAUSTED", "runtime pressure guard currently owns pause"}
			}
			action = "resume"
		case "created", "stopped":
			if !j.Config.Lifecycle.WakeStopped {
				return &Failure{"SERVICE_NOT_READY", "cold wake is disabled"}
			}
			action = "start"
		default:
			return &Failure{"RECOVERY_REQUIRED", "wake requires a known eligible state"}
		}
	}
	target := map[string]string{"pause": "paused", "resume": "running", "start": "running", "stop": "stopped", "delete": "absent"}[action]
	if target == "" {
		return registry.ErrInvalid
	}
	valid := map[string]bool{"start": o.State == "created" || o.State == "stopped", "stop": o.State == "running", "resume": o.State == "paused", "pause": o.State == "running", "delete": o.State == "created" || o.State == "stopped" || o.State == "paused" || o.State == "running"}
	if !valid[action] {
		return &Failure{"STATE_CONFLICT", fmt.Sprintf("%s is unavailable in %s", action, o.State)}
	}
	if action == "stop" || action == "pause" || action == "delete" {
		if err = j.checkHolds(ctx, action); err != nil {
			return err
		}
	}
	if action == "pause" {
		j.Intent.PauseID = "p" + op.ID[3:]
	}
	if action == "resume" {
		if j.Binding.PauseStatus == "active" {
			j.Intent.PauseID = j.Binding.RuntimePauseID
		} else if !o.PressurePaused() {
			return &Failure{"RECOVERY_REQUIRED", "saved execution has no matching pause identity"}
		}
	}
	if op.Kind == "idle_pause" {
		j.mu.Lock()
		if j.holds[op.MachineID] != 0 {
			j.mu.Unlock()
			return &Failure{"ACTIVE_ACTIVITY", "activity arrived before idle dispatch"}
		}
		err = j.StageApply(ctx, action, target, func(ctx context.Context, tx *sql.Tx) error {
			var pending bool
			if err := tx.QueryRowContext(ctx, "SELECT wake_pending FROM operations WHERE id=?", j.Op.ID).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return &Failure{"ACTIVE_ACTIVITY", "activity arrived during idle preflight"}
			}
			return nil
		})
		j.mu.Unlock()
	} else {
		err = j.Stage(ctx, action, target)
	}
	if err != nil {
		return err
	}
	switch action {
	case "start":
		err = j.start(ctx, name)
	case "pause":
		_, err = j.Runtime.Pause(ctx, name, j.Intent.PauseID)
	case "resume":
		_, err = j.Runtime.Resume(ctx, name, j.Intent.PauseID)
	case "stop":
		_, err = j.Runtime.Stop(ctx, name)
	case "delete":
		_, err = j.Runtime.Delete(ctx, name)
	}
	if err != nil {
		return err
	}
	j.Written = true
	return j.verify(ctx)
}
func (j *Job) reconcile(ctx context.Context) error {
	j.Written = true
	if fn := j.Recover[j.Op.Kind]; fn != nil {
		if err := fn(ctx, j); err != nil {
			return j.fail(ctx, err)
		}
		return nil
	}
	if j.Intent.Target == "" {
		return j.fail(ctx, errors.New("dispatched operation needs specific outcome evidence"))
	}
	if err := j.verify(ctx); err != nil {
		return j.fail(ctx, err)
	}
	return nil
}
func (j *Job) verify(ctx context.Context) error {
	o, err := j.loadOwned(ctx)
	if j.Intent.Target == "absent" && errors.Is(err, rt.ErrNotFound) {
		return j.finishDelete(ctx, nil)
	}
	if err != nil {
		return err
	}
	if o.State != j.Intent.Target || (o.State == "running" && !o.Identity.Complete()) {
		return fmt.Errorf("observed %s without confirmed target identity/state %s", o.State, j.Intent.Target)
	}
	x := Evidence(o)
	x.WorkloadError, err = j.workloadError(o)
	if err != nil {
		return err
	}
	power := o.State
	if power == "created" {
		power = "stopped"
	}
	r := registry.TransitionRequest{Effect: registry.EffectApplied, Observation: &x, PromoteBinding: j.Binding.Status != "current", DesiredPower: power}
	if j.Intent.Stage == "pause" {
		x.RuntimePauseID = j.Intent.PauseID
		x.PauseStatus = "active"
	}
	if j.Intent.Stage == "resume" {
		x.PauseStatus = "consumed"
	}
	if j.Op.Kind == "create" && j.Intent.Stage == "create" {
		var req Create
		if err = json.Unmarshal(j.Op.Request, &req); err != nil {
			return err
		}
		if req.Start {
			if err = j.Stage(ctx, "start", "running"); err != nil {
				return err
			}
			if err = j.start(ctx, j.Op.RuntimeName); err != nil {
				return err
			}
			return j.verify(ctx)
		}
	}
	if j.Op.Kind == "fork" {
		if o.ParentMachine != j.Intent.Source {
			return errors.New("child runtime parent mismatch")
		}
		r.Apply = func(ctx context.Context, tx *sql.Tx) error {
			for _, kind := range []string{"logical_origin", "live_branch_resource"} {
				res, err := tx.ExecContext(ctx, `INSERT INTO dependencies(parent_binding_id,child_binding_id,kind,observed_at,status) SELECT id,?,?,?,'active' FROM runtime_bindings WHERE runtime_name=? AND machine_id=?`, j.Binding.ID, kind, time.Now().UnixMilli(), j.Intent.Source, j.Op.SourceMachineID)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil || n != 1 {
					return registry.ErrGeneration
				}
			}
			return nil
		}
	}
	if j.Op.Kind == "reboot" {
		if j.Intent.RebootSource == nil || !j.Intent.RebootStopped || j.Intent.RebootSource.Equal(o.Identity) {
			return errors.New("reboot did not prove a different running execution")
		}
		r.Result = JSON(map[string]string{"machine_id": j.Op.MachineID})
	}
	if o.State == "running" {
		adopted := j.guestReady(ctx, &x)
		if x.GuestManagementStatus == "ready" {
			keyRev, _ := j.SSHKeyRevision(ctx)
			pub, sshErr := j.InstallSSH(ctx, j.Binding)
			if sshErr != nil {
				x.GuestManagementEvidence = JSON(map[string]any{"task_manager": x.GuestManagementEvidence, "ssh_ready": false})
			} else {
				x.GuestManagementEvidence = JSON(map[string]any{"task_manager": x.GuestManagementEvidence, "ssh_ready": true, "ssh_key_revision": keyRev, "ssh_host_key": pub})
			}
		}
		if len(adopted) > 0 {
			prev := r.Apply
			r.Apply = func(ctx context.Context, tx *sql.Tx) error {
				if prev != nil {
					if e := prev(ctx, tx); e != nil {
						return e
					}
				}
				return SaveAdopted(ctx, tx, j.Binding, adopted)
			}
		}
	}
	if j.Intent.WorkloadFailure != nil && (j.Op.Kind == "create" || j.Op.Kind == "start" || j.Op.Kind == "reboot") {
		r.Error = JSON(map[string]string{"code": registry.WorkloadStartFailed, "message": j.Intent.WorkloadFailure.Message})
		return j.finish(ctx, registry.Failed, r)
	}
	return j.Done(ctx, r)
}
func (j *Job) guestReady(ctx context.Context, x *registry.Observation) (adopted []tasks.Task) {
	x.GuestManagementStatus = "degraded"
	x.GuestManagementEvidence = JSON(map[string]string{"reason": "handshake unavailable"})
	m, err := j.DB.GetMachine(ctx, j.Op.MachineID)
	if err != nil {
		return
	}
	tpl, err := j.DB.GetTemplate(ctx, m.TemplateID)
	if err != nil || tpl.GuestRelease == "" {
		return
	}
	req := tasks.Request{Method: "bind", Binding: GuestBinding(j.Binding), OperationID: j.Op.ID}
	if j.Op.Kind == "fork" {
		src, e := j.DB.GetMachine(ctx, j.Op.SourceMachineID)
		if e != nil || src.CurrentBinding == nil || j.CheckSameRuntime(*src.CurrentBinding) != nil {
			return
		}
		req.Method = "adopt_live_fork"
		req.Source = GuestBinding(*src.CurrentBinding)
	}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err = j.Call(probe, j.Binding, tasks.Request{Method: "hello"})
	if err != nil {
		_, err = j.Runtime.Exec(probe, j.Binding.RuntimeName, rt.ExecRequest{Command: []string{tasks.BootstrapPath}, Background: true})
		if err != nil {
			return
		}
	}
	for probe.Err() == nil {
		res, err := j.Call(probe, j.Binding, req)
		if err == nil && res.Binding != nil && *res.Binding == *req.Binding {
			hello, err := j.Call(probe, j.Binding, tasks.Request{Method: "hello"})
			if err == nil && hello.Hello != nil {
				x.GuestManagementStatus = "ready"
				x.GuestManagementEvidence = JSON(hello.Hello)
			}
			return res.Tasks
		}
		select {
		case <-probe.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
	return
}
func (j *Job) checkHolds(ctx context.Context, action string) error {
	j.mu.Lock()
	holds := j.holds[j.Op.MachineID]
	j.mu.Unlock()
	if holds > 0 {
		return &Failure{"ACTIVE_ACTIVITY", "machine has active connections"}
	}
	var n int
	if err := j.DB.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM dependencies WHERE parent_binding_id=? AND kind='live_branch_resource' AND status!='released'", j.Binding.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return &Failure{"DEPENDENCY_BLOCKED", "live fork child retains a native resource dependency"}
	}
	if err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM leases WHERE machine_id=? AND binding_generation=? AND state!='released')+(SELECT COUNT(*) FROM exec_sessions WHERE binding_id=? AND state NOT IN ('done','exited','lost','failed'))`, j.Op.MachineID, j.Binding.Generation, j.Binding.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return &Failure{"ACTIVE_ACTIVITY", "active lease or exec session"}
	}
	var opts Action
	if err := json.Unmarshal(j.Op.Request, &opts); err != nil {
		return err
	}
	// A disconnected client or stale host cache cannot prove a task ended.
	if j.Binding.ObservedState == "running" && j.Binding.GuestManagementStatus == "ready" {
		res, err := j.Call(ctx, j.Binding, tasks.Request{Method: "list"})
		if err != nil {
			return &Failure{"ACTIVE_ACTIVITY", "cannot verify guest task state"}
		}
		for _, t := range res.Tasks {
			if t.Namespace != j.Binding.TaskNamespace || t.MachineID != j.Binding.MachineID {
				return registry.ErrStaleObservation
			}
			if _, err := j.DB.DB().ExecContext(ctx, "UPDATE tasks SET state=?,exit_code=?,observed_at=?,result_json=? WHERE id=? AND task_namespace=? AND observed_at<=?", t.State, t.ExitCode, t.ObservedAt.UnixMilli(), string(JSON(t)), t.ID, t.Namespace, t.ObservedAt.UnixMilli()); err != nil {
				return err
			}
			if !t.Terminal() && (action == "stop" || action == "delete") && opts.CancelTasks {
				if _, err := j.CancelGuestTask(ctx, tasks.Request{Method: "cancel", TaskID: t.ID}); err != nil {
					return err
				}
				continue
			}
			if t.Terminal() {
				continue
			}
			if action == "pause" && opts.AllowActive && t.State == "running" {
				continue
			}
			return &Failure{"ACTIVE_ACTIVITY", "guest task " + t.ID + " is " + t.State}
		}
	}
	if action == "pause" && opts.AllowActive {
		return nil
	}
	if err := j.DB.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE machine_id=? AND binding_generation=? AND state NOT IN ('succeeded','failed','cancelled','interrupted')", j.Op.MachineID, j.Binding.Generation).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return &Failure{"ACTIVE_ACTIVITY", "task record requires reconciliation"}
	}
	return nil
}

func SaveAdopted(ctx context.Context, tx *sql.Tx, b registry.Binding, ts []tasks.Task) error {
	for _, t := range ts {
		if t.ID == "" || t.Namespace != b.TaskNamespace || t.MachineID != b.MachineID || t.Generation != b.Generation ||
			(t.OriginMachineID == "") != (t.OriginTaskID == "") {
			return errors.New("adopted task identity mismatch")
		}
		token := "origin:" + t.ID
		if t.OriginTaskID == "" {
			token = "observed:" + t.ID
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,exit_code,origin_machine_id,origin_task_id,observed_at,result_json,environment_revision)
			VALUES(?,?,?,?,?,?,'','{}',?,?,NULLIF(?,''),NULLIF(?,''),?,?, (SELECT environment_revision FROM tasks WHERE machine_id=? AND id=?)) ON CONFLICT(id) DO NOTHING`,
			t.ID, b.MachineID, b.Generation, t.Namespace, t.ID, token, t.State, t.ExitCode, t.OriginMachineID, t.OriginTaskID, t.ObservedAt.UnixMilli(), string(JSON(t)), t.OriginMachineID, t.OriginTaskID)
		if err != nil {
			return err
		}
		if n, err := inserted.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			var same bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND machine_id=? AND binding_generation=?
				AND task_namespace=? AND COALESCE(origin_machine_id,'')=? AND COALESCE(origin_task_id,'')=?)`,
				t.ID, b.MachineID, b.Generation, t.Namespace, t.OriginMachineID, t.OriginTaskID).Scan(&same)
			if err != nil {
				return err
			}
			if !same {
				return registry.ErrGeneration
			}
		}
	}
	return nil
}

// TaskRunning performs any necessary wake under the already accepted task's
// durable ownership. A restart after the resume intent reobserves the same VM.
func (j *Job) TaskRunning(ctx context.Context, recovering bool) error {
	o, err := j.loadOwned(ctx)
	if err != nil {
		return err
	}
	if o.State != "running" {
		if recovering {
			return errors.New("task wake was dispatched and its execution is unconfirmed")
		}
		action := "resume"
		pid := ""
		switch o.State {
		case "paused":
			if o.PressurePaused() {
				return &Failure{"RESOURCE_EXHAUSTED", "pressure pause requires explicit resume"}
			}
			if j.Binding.PauseStatus != "active" || j.Binding.RuntimePauseID == "" {
				return &Failure{"RECOVERY_REQUIRED", "saved execution identity requires reconciliation"}
			}
			pid = j.Binding.RuntimePauseID
		case "stopped", "created":
			if !j.Config.Lifecycle.WakeStopped {
				return &Failure{"SERVICE_NOT_READY", "cold wake is disabled"}
			}
			action = "start"
		default:
			return &Failure{"RECOVERY_REQUIRED", "unusable task execution state"}
		}
		// Acquire the node heavy permit in the same transaction that upgrades this
		// light task operation. Never queue a second resume under another owner.
		if !j.Op.Heavy {
			err := j.DB.Write(ctx, func(tx *sql.Tx) error {
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM operations WHERE heavy=1 AND state IN ('dispatching','observing','recovery_required') AND id!=?", j.Op.ID).Scan(&n); err != nil {
					return err
				}
				if n >= j.Config.Lifecycle.Heavy {
					return &Failure{"RESOURCE_EXHAUSTED", "heavy operation already in flight"}
				}
				_, err := tx.ExecContext(ctx, "UPDATE operations SET heavy=1 WHERE id=? AND state='dispatching'", j.Op.ID)
				return err
			})
			if err != nil {
				return err
			}
			j.Op.Heavy = true
		}
		j.Intent.PauseID = pid
		if err = j.Stage(ctx, "task_wake", ""); err != nil {
			return err
		}
		if action == "resume" {
			_, err = j.Runtime.Resume(ctx, j.Binding.RuntimeName, pid)
		} else {
			err = j.start(ctx, j.Binding.RuntimeName)
		}
		if err != nil {
			return err
		}
		j.Written = true
		o, err = j.loadOwned(ctx)
		if err != nil {
			return err
		}
	}
	if o.State != "running" || !o.Identity.Complete() {
		return errors.New("task requires confirmed current execution")
	}
	if !recovering && j.Intent.Stage != "task_wake" && j.Binding.GuestManagementStatus == "ready" {
		return nil
	}
	x := Evidence(o)
	x.WorkloadError, err = j.workloadError(o)
	if err != nil {
		return err
	}
	if j.Binding.PauseStatus == "active" {
		x.PauseStatus = "consumed"
	}
	j.guestReady(ctx, &x)
	if err = j.transition(ctx, registry.TransitionRequest{State: registry.Dispatching, Stage: "task_ready", Dispatch: JSON(j.Intent), Observation: &x}); err != nil {
		return err
	}
	if x.GuestManagementStatus != "ready" {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "Guest Task Manager handshake unavailable"}
	}
	return nil
}

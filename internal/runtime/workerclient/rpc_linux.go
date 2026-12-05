package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"

	"golang.org/x/sys/unix"

	rt "sandbox-platform/internal/runtime"
)

// BindingControl exposes only the operations used for an already resolved
// binding. Descriptor and peer-identity checks belong to the local Worker.
type BindingControl interface {
	LookupAttachment(context.Context, Execution) (NetworkAttachment, error)
	DialAttachment(context.Context, NetworkAttachment, uint16, string) (net.Conn, error)
	LookupPacketWakeEndpoint(context.Context, Execution) (PacketWakeEndpoint, error)
	PacketWakeRule(context.Context, Execution, PacketWakeRule, string, string) (json.RawMessage, error)
	ManagedCPULimit(context.Context, Execution) (CPULimitReceipt, error)
	SetManagedCPULimit(context.Context, string, Execution, *uint32) (CPULimitReceipt, error)
	ComputeResources(context.Context, Execution) (ComputeResources, error)
	ResizeResources(context.Context, string, Execution, ResourceChange) (ResizeReceipt, error)
	StatePointCapture(context.Context, Execution, string, string, string) (json.RawMessage, error)
	ReleaseStatePoint(ctx context.Context, captureID, manifestDigest, operationID, sourceBundle string) error
}

func ForAdapter(adapter rt.Adapter, bundle string) BindingControl {
	return adapterAs[BindingControl](adapter, bundle)
}

func (c Client) ResizeResources(ctx context.Context, id string, ref Execution, change ResourceChange) (ResizeReceipt, error) {
	return c.Resize(ctx, id, ref, change)
}

// QueryInstanceBinding reads the local catalog slot without asking Serve to
// register a Bundle or dispatch an operation.
func (c Client) QueryInstanceBinding(ctx context.Context, instanceID string) (rt.LaunchBinding, error) {
	if instanceID == "" {
		return rt.LaunchBinding{}, rt.ErrInvalid
	}
	binding, err := callJSON[rt.LaunchBinding](c, ctx, request{Method: "QueryInstanceBinding", Payload: map[string]string{"instance_id": instanceID}})
	if err != nil {
		return binding, err
	}
	if binding.InstanceID != instanceID || binding.ExecutionEpoch < 0 ||
		(binding.IncarnationID != nil && (binding.ExecutionEpoch == 0 || *binding.IncarnationID == "")) {
		return rt.LaunchBinding{}, errors.New("Worker returned an invalid binding identity")
	}
	return binding, nil
}

// QueryOperation reads a scoped receipt from resourced without invoking Serve.
func (c Client) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	var receipt rt.OperationReceipt
	raw, file, err := c.call(ctx, request{Method: "QueryOperation", OperationID: id}, nil, &descriptor{ResourceID: id, Role: "document"})
	if err != nil {
		return receipt, err
	}
	if file != nil {
		defer file.Close()
		var document struct{ Bytes int64 }
		const seals = unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
		sealed, sealErr := unix.FcntlInt(file.Fd(), unix.F_GET_SEALS, 0)
		if json.Unmarshal(raw, &document) != nil || document.Bytes < 1 || document.Bytes > 8<<20 || sealErr != nil || sealed&seals != seals {
			return receipt, errors.New("invalid Worker operation document")
		}
		raw, err = io.ReadAll(io.LimitReader(file, document.Bytes+1))
		if err != nil || int64(len(raw)) != document.Bytes {
			return receipt, errors.New("incomplete Worker operation document")
		}
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return receipt, err
	}
	if id == "" || receipt.OperationID != id || receipt.RouteID != "deep" || receipt.BundleDigest != c.Bundle || receipt.Revision < 1 {
		return rt.OperationReceipt{}, errors.New("Worker operation receipt has a different scope")
	}
	return receipt, nil
}

func (c Client) WaitOperationChange(ctx context.Context, in rt.OperationChange) (bool, error) {
	out, err := callJSON[struct{ Changed bool `json:"changed"` }](c, ctx, request{Method: "WaitOperationChange", Payload: in})
	if err != nil {
		var fault *Fault
		if errors.As(err, &fault) && fault.Code == "E_CAPABILITY_UNSUPPORTED" {
			return false, rt.ErrUnsupported
		}
		return false, err
	}
	return out.Changed, nil
}

// WorkerAllocations are reservations in the shared Worker admission ledger.
type WorkerAllocations struct {
	VCPUs     *uint32 `json:"vcpus"`
	MemoryMiB *uint64 `json:"memory_mib"`
}

func (c Client) WorkerAllocations(ctx context.Context) (WorkerAllocations, error) {
	reply, err := callJSON[struct{ Allocated WorkerAllocations `json:"allocated"` }](c, ctx, request{Method: "QueryWorkerBudget"})
	if err != nil {
		return WorkerAllocations{}, err
	}
	if reply.Allocated.VCPUs == nil || reply.Allocated.MemoryMiB == nil {
		return WorkerAllocations{}, errors.New("Worker budget did not report CPU and memory reservations")
	}
	return reply.Allocated, nil
}

type BucketBaseRegistration struct {
	ResourceID     string `json:"resource_id"`
	ClosureDigest  string `json:"closure_digest"`
	ManifestDigest string `json:"manifest_digest"`
	MemberDigest   string `json:"member_digest"`
	MemberBytes    int64  `json:"member_bytes"`
	BrokerSocket   string `json:"broker_socket"`
}

func (c Client) RegisterBucketBase(ctx context.Context, in BucketBaseRegistration) error {
	observed, err := callJSON[BucketBaseRegistration](c, ctx, request{Method: "RegisterBucketBase", Payload: in})
	if err != nil {
		return err
	}
	in.BrokerSocket = ""
	if in != observed {
		return errors.New("Worker Bucket base receipt differs")
	}
	return nil
}

func BucketExecution(ref rt.ExecutionRef) Execution {
	return Execution{InstanceID: ref.InstanceID, IncarnationID: ref.IncarnationID, Epoch: ref.ExecutionEpoch}
}

func (c Client) BucketStatus(ctx context.Context, expected rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	return c.bucket(ctx, "BucketStatus", expected, nil)
}

func (c Client) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	if in.InstanceID != in.Expected.InstanceID {
		return rt.BucketStorageStatus{}, rt.ErrInvalid
	}
	return c.bucket(ctx, "BucketConfigure", in.Expected, struct {
		Backend string `json:"backend,omitempty"`
		Attempt string `json:"attempt_id"`
		Sync    bool   `json:"sync,omitempty"`
	}{in.Backend, in.AttemptID, in.Sync})
}

func (c Client) bucket(ctx context.Context, method string, ref rt.ExecutionRef, payload any) (rt.BucketStorageStatus, error) {
	expected := BucketExecution(ref)
	raw, _, err := c.call(ctx, request{Method: method, Expected: &expected, Payload: payload}, nil, nil)
	var out rt.BucketStorageStatus
	if err != nil {
		return out, BucketFault(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, rt.ErrUnavailable
	}
	return out, nil
}

func BucketFault(err error) error {
	var fault *Fault
	if !errors.As(err, &fault) {
		return err
	}
	switch fault.Code {
	case "E_CAPABILITY_UNSUPPORTED":
		return rt.ErrUnsupported
	case "E_STALE_EXECUTION", "E_IDEMPOTENCY_CONFLICT", "E_STATE_CONFLICT":
		return rt.ErrConflict
	case "E_OPERATION_ACTIVE", "E_BUCKET_STORAGE_UNAVAILABLE":
		return rt.ErrUnavailable
	default:
		return err
	}
}

const diskBackupMethod = "DiskBackup"

func (c Client) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	if in.SourceBundle != "" {
		if in.Action != rt.DiskBackupDelete {
			return rt.DiskBackupReceipt{}, rt.ErrInvalid
		}
		c.Bundle = in.SourceBundle
	}
	expected := BucketExecution(in.Expected)
	out, err := callJSON[rt.DiskBackupReceipt](c, ctx, request{
		Method: diskBackupMethod, OperationID: in.AttemptID, Expected: &expected,
		Payload: struct {
			Action            string `json:"action"`
			AttemptID         string `json:"attempt_id"`
			BackupID          string `json:"backup_id"`
			OwnerEpoch        int64  `json:"owner_epoch"`
			BindingGeneration int64  `json:"binding_generation"`
		}{in.Action, in.AttemptID, in.BackupID, in.OwnerEpoch, in.BindingGeneration},
	})
	return out, workerReplyError(diskBackupMethod, err)
}

type DiskClosureImport struct {
	ID                   string          `json:"import_id"`
	ClosureDigest        string          `json:"closure_digest"`
	WorkerManifestDigest string          `json:"worker_manifest_digest"`
	ReaderID             string          `json:"state_reader_id"`
	GenerationIDs        []string        `json:"generation_ids"`
	BundleManifest       json.RawMessage `json:"bundle_manifest"`
}

type DiskClosureReceipt struct {
	ID            string   `json:"import_id"`
	ClosureDigest string   `json:"closure_digest"`
	GenerationIDs []string `json:"generation_ids"`
	Phase         string   `json:"phase"`
}

func (c Client) ImportImmutableClosure(ctx context.Context, input DiskClosureImport, directory *os.File) (DiskClosureReceipt, error) {
	if directory == nil {
		return DiskClosureReceipt{}, errors.New("disk closure import requires a readable directory descriptor")
	}
	info, statErr := directory.Stat()
	flags, flagsErr := unix.FcntlInt(directory.Fd(), unix.F_GETFL, 0)
	if statErr != nil || flagsErr != nil || !info.IsDir() || flags&(unix.O_ACCMODE|unix.O_PATH) != unix.O_RDONLY {
		return DiskClosureReceipt{}, errors.New("disk closure import requires a readable directory descriptor")
	}
	result, _, err := c.call(ctx, request{Method: "ImportImmutableClosure", Payload: input,
		Descriptors: []descriptor{{ResourceID: input.ID, Role: "closure_directory"}}}, directory, nil)
	if err != nil {
		return DiskClosureReceipt{}, err
	}
	var receipt DiskClosureReceipt
	if err := json.Unmarshal(result, &receipt); err != nil || receipt.ID != input.ID || receipt.ClosureDigest != input.ClosureDigest ||
		receipt.Phase != "imported" || !slices.Equal(receipt.GenerationIDs, input.GenerationIDs) {
		return DiskClosureReceipt{}, workerReplyError("ImportImmutableClosure", errors.New("Worker disk closure receipt differs from the requested scope"))
	}
	return receipt, nil
}

func (c Client) ReleaseImmutableClosure(ctx context.Context, id, closureDigest, workerManifestDigest string) error {
	receipt, err := callJSON[DiskClosureReceipt](c, ctx, request{Method: "ReleaseImmutableClosure", Payload: map[string]string{
		"import_id": id, "closure_digest": closureDigest, "worker_manifest_digest": workerManifestDigest,
	}})
	if err != nil {
		return workerReplyError("ReleaseImmutableClosure", err)
	}
	if receipt.ID != id || receipt.ClosureDigest != closureDigest || receipt.Phase != "released" {
		return workerReplyError("ReleaseImmutableClosure", errors.New("Worker disk closure release receipt differs from the requested scope"))
	}
	return nil
}

type NetworkMembership = rt.NetworkPolicy

type NetworkMembershipRequest struct {
	Expected   Execution         `json:"expected"`
	Membership NetworkMembership `json:"membership"`
}

type MembershipControl interface {
	ApplyMachineNetworkMembership(context.Context, NetworkMembershipRequest) (NetworkMembership, error)
}

func MembershipForAdapter(adapter rt.Adapter, bundle string) MembershipControl {
	return adapterAs[MembershipControl](adapter, bundle)
}

func (c Client) ApplyMachineNetworkMembership(ctx context.Context, change NetworkMembershipRequest) (NetworkMembership, error) {
	receipt, err := callJSON[NetworkMembership](c, ctx, request{
		Method: "ApplyMachineNetworkMembership", Expected: &change.Expected, Payload: change.Membership,
	})
	if err != nil {
		var fault *Fault
		if errors.As(err, &fault) {
			return NetworkMembership{}, err
		}
		return NetworkMembership{}, rt.ErrUncertain
	}
	if receipt.PolicyRevision != change.Membership.PolicyRevision || receipt.Isolated != change.Membership.Isolated || receipt.Networks == nil ||
		!slices.Equal(receipt.Networks, change.Membership.Networks) {
		return NetworkMembership{}, rt.ErrUncertain
	}
	return receipt, nil
}

const FenceOverlayTransfer = "FenceOverlayTransfer"

type OverlayFenceRequest struct {
	Expected Execution       `json:"expected"`
	Transfer NetworkTransfer `json:"transfer"`
}

type OverlaySourceFence struct {
	Transfer                 NetworkTransfer `json:"transfer"`
	MigrationID              string          `json:"migration_id"`
	MachineID                string          `json:"machine_id"`
	SourceWorkerID           string          `json:"source_worker_id"`
	ExpectedOwnerEpoch       int64           `json:"expected_owner_epoch"`
	SourceInstanceID         string          `json:"source_instance_id"`
	SourceIncarnationID      string          `json:"source_incarnation_id"`
	SourceExecutionEpoch     int64           `json:"source_execution_epoch"`
	SourceAttachmentID       string          `json:"source_attachment_id"`
	SourceAttachmentRevision int64           `json:"source_attachment_revision"`
	RouteDomainID            string          `json:"route_domain_id"`
	PrivateAddress           netip.Addr      `json:"private_ipv4"`
}

func (f OverlaySourceFence) Execution() Execution {
	return Execution{InstanceID: f.SourceInstanceID, IncarnationID: f.SourceIncarnationID, Epoch: f.SourceExecutionEpoch}
}

func (f OverlaySourceFence) Matches(t NetworkTransfer, execution Execution) bool {
	return f.Transfer == t && f.MigrationID == t.MigrationID && f.MachineID == t.MachineID && f.SourceWorkerID == t.SourceWorkerID &&
		f.ExpectedOwnerEpoch == t.ExpectedOwnerEpoch && f.SourceExecutionEpoch > 0 && f.SourceInstanceID != "" &&
		f.SourceIncarnationID != "" && f.Execution() == execution &&
		f.SourceAttachmentID == t.AttachmentID && f.SourceAttachmentRevision == t.AttachmentRevision &&
		f.RouteDomainID == t.RouteDomainID && f.PrivateAddress == t.PrivateAddress
}

type OverlayFenceControl interface {
	FenceTransferSource(context.Context, OverlayFenceRequest) (OverlaySourceFence, error)
}

func (c Client) FenceTransferSource(ctx context.Context, in OverlayFenceRequest) (OverlaySourceFence, error) {
	raw, _, err := c.call(ctx, request{
		Method: FenceOverlayTransfer, Expected: &in.Expected,
		Payload: struct{ Transfer NetworkTransfer `json:"transfer"` }{in.Transfer},
	}, nil, nil)
	if err != nil {
		return OverlaySourceFence{}, err
	}
	var out OverlaySourceFence
	if json.Unmarshal(raw, &out) != nil || !out.Matches(in.Transfer, in.Expected) {
		return OverlaySourceFence{}, rt.ErrUncertain
	}
	return out, nil
}

type PacketWakeEndpoint struct {
	AttachmentID string `json:"attachment_id"`
	NetworkID    string `json:"network_id"`
	PrivateIPv4  string `json:"private_ipv4"`
	GuestIPv4    string `json:"guest_ipv4"`
	DNSName      string `json:"dns_name"`
}

type PacketWakeRule struct {
	SourceAttachmentID string     `json:"source_attachment_id"`
	TargetAttachmentID string     `json:"target_attachment_id"`
	Transport          string     `json:"transport"`
	GuestPort          uint16     `json:"guest_port"`
	Enabled            *bool      `json:"enabled,omitempty"`
	ExpectedRevision   *int64     `json:"expected_revision,omitempty"`
	SourceExecution    *Execution `json:"source_execution,omitempty"`
}

func (c Client) LookupPacketWakeEndpoint(ctx context.Context, execution Execution) (PacketWakeEndpoint, error) {
	endpoint, err := callJSON[PacketWakeEndpoint](c, ctx, request{Method: "QueryPrivatePacketWakeEndpoint", Expected: &execution})
	if err != nil {
		return endpoint, err
	}
	if endpoint.AttachmentID == "" || endpoint.NetworkID == "" {
		return endpoint, errors.New("Worker returned an incomplete private wake endpoint")
	}
	return endpoint, nil
}

func (c Client) PacketWakeRule(ctx context.Context, execution Execution, rule PacketWakeRule, operationID, digest string) (json.RawMessage, error) {
	method := "QueryPrivatePacketWakeRule"
	if rule.Enabled != nil {
		method = "ApplyPrivatePacketWakeRule"
	}
	result, _, err := c.call(ctx, request{Method: method, Expected: &execution, Payload: rule,
		OperationID: operationID, RequestDigest: digest}, nil, nil)
	if err == nil && (len(result) == 0 || result[0] != '{') {
		err = workerReplyError(method, errors.New("Worker packet wake rule result is incomplete"))
	}
	return result, err
}

func (c Client) StatePointCapture(ctx context.Context, ref Execution, operation, digest, capture string) (json.RawMessage, error) {
	if operation == "" || digest == "" || capture == "" {
		return nil, errors.New("StatePoint observation requires a capture operation")
	}
	result, _, err := c.call(ctx, request{
		Method: "QueryStatePoint", Expected: &ref, OperationID: operation, RequestDigest: digest,
		Payload: struct{ CaptureID string `json:"capture_id"` }{capture},
	}, nil, nil)
	return result, err
}

type statePointIdentity struct {
	CaptureID      string `json:"capture_id"`
	ManifestDigest string `json:"manifest_digest"`
}

func (c Client) ReleaseStatePoint(ctx context.Context, captureID, manifestDigest, _ string, sourceBundle string) error {
	// The connection selects the Worker; the RPC bundle selects the capture's
	// historical scope in that Worker's catalog, not the installed Serve.
	c.Bundle = sourceBundle
	identity := statePointIdentity{CaptureID: captureID, ManifestDigest: manifestDigest}
	receipt, err := callJSON[struct {
		statePointIdentity
		Phase string `json:"phase"`
	}](c, ctx, request{Method: "ReleaseStatePoint", Payload: identity})
	if err != nil {
		return err
	}
	if receipt.statePointIdentity != identity || receipt.Phase != "released" {
		return errors.New("Worker StatePoint release receipt differs from the checkpoint")
	}
	return nil
}

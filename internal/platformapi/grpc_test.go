package platformapi

import (
	"crypto/x509"
	"errors"
	"io"
	"net/http/httptest"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	platformv1 "sandbox-platform/api/grpc/v1"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestPublicGRPCGeneratedClientUsesManagementContracts(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	ctx := t.Context()
	s.Engine = lifecycle.New(db, rt.NewResolver(&machineTokenTestRuntime{}, nil), s.Config)
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "test", Version: 1, ImageDigest: "fixture", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_rpc','rpc','template',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,power_state)
		VALUES('b_rpc','m_rpc',1,'rpc','current','rpc','test','running');
		UPDATE machines SET current_binding_id='b_rpc' WHERE id='m_rpc'`); err != nil {
		t.Fatal(err)
	}
	limited := issueScopedToken(t, s, db, owner, "files only",
		auth.Scope{Access: auth.AccessMachine, MachineIDs: []string{"m_rpc"}, Actions: []string{auth.ActionFiles}})
	server := httptest.NewUnstartedServer(s)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	s.Config.API.PublicOrigin = server.URL
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	connection, err := grpc.NewClient(server.Listener.Addr().String(), grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(pool, "")))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	rpc := platformv1.NewPlatformServiceClient(connection)

	if _, err := rpc.ListMachines(ctx, &platformv1.ListMachinesRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no bearer: %v", err)
	}
	ownerCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	control, err := rpc.GetControl(ownerCtx, &platformv1.GetControlRequest{})
	if err != nil || control.GetControlEpoch() == "" {
		t.Fatalf("control: %v, %v", control, err)
	}
	page, err := rpc.ListMachines(ownerCtx, &platformv1.ListMachinesRequest{Limit: 1})
	if err != nil || len(page.GetMachines()) != 1 || page.GetMachines()[0].GetMachineId() != "m_rpc" {
		t.Fatalf("machines: %v, %v", page, err)
	}
	machine, err := rpc.GetMachine(ownerCtx, &platformv1.GetMachineRequest{MachineId: "m_rpc"})
	if err != nil || machine.GetRevision() != 1 {
		t.Fatalf("machine: %v, %v", machine, err)
	}
	if _, err := rpc.GetMachine(ownerCtx, &platformv1.GetMachineRequest{MachineId: "m_missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing machine: %v", err)
	}
	input := &platformv1.StartExecRequest{
		MachineId: "m_rpc", Argv: []string{"echo", "test"}, MachineRevision: &machine.Revision,
		ControlEpoch: control.ControlEpoch, IdempotencyKey: "rpc-contract",
	}
	filesCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+limited)
	_, err = rpc.StartExec(filesCtx, input)
	denial := status.Convert(err)
	if denial.Code() != codes.PermissionDenied || len(denial.Details()) != 1 {
		t.Fatalf("files-only token started exec: %v", denial)
	}
	info, ok := denial.Details()[0].(*errdetails.ErrorInfo)
	if !ok || info.GetReason() != "PERMISSION_DENIED" || info.GetMetadata()["request_id"] == "" {
		t.Fatalf("missing structured platform error: %v", denial.Details())
	}
	started, err := rpc.StartExec(ownerCtx, input)
	if err != nil || started.GetExecId() == "" {
		t.Fatalf("start: %v, %v", started, err)
	}
	replayed, err := rpc.StartExec(ownerCtx, input)
	if err != nil || replayed.GetExecId() != started.GetExecId() {
		t.Fatalf("replay: %v, %v", replayed, err)
	}

	stream, err := rpc.StreamExecOutput(ownerCtx, &platformv1.StreamExecOutputRequest{ExecId: started.ExecId, Cursor: 4})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := stream.Recv()
	if err != nil || !frame.GetDone() || frame.GetExitCode() != 0 || len(frame.GetOutput()) != 1 ||
		string(frame.GetOutput()[0].GetData()) != "echo test" || frame.GetOutput()[0].GetOffset() != 4 {
		t.Fatalf("stream frame: %v, %v", frame, err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not finish: %v", err)
	}
}

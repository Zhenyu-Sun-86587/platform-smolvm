package nodegateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func TestMigrationPeerGrantCannotChangeRoundOrKey(t *testing.T) {
	ca := newTestCA(t)
	source := testAuthority
	source.WorkerID = "worker-source"
	signer, sourcePin := ca.leaf(t, nodeproto.WorkerURI(source), x509.ExtKeyUsageServerAuth)
	impostor, _ := ca.leaf(t, nodeproto.WorkerURI(source), x509.ExtKeyUsageServerAuth)
	destination, destPin := ca.leaf(t, nodeproto.WorkerURI(testAuthority), x509.ExtKeyUsageServerAuth)
	_, controllerPin := ca.leaf(t, nodeproto.ControllerURI(testAuthority), x509.ExtKeyUsageClientAuth)
	ep := rt.MigrationEndpoint{
		WorkerID: testAuthority.WorkerID, RuntimeInstanceID: testRoute.RuntimeInstanceID,
		LocalInstanceID: testRoute.LocalInstanceID, RuntimeName: "vm", BundleDigest: testRoute.BundleDigest,
		ReaderID: "reader", BindingID: "target-binding", Generation: 2, OwnerEpoch: 2,
		Execution: rt.ExecutionRef{InstanceID: nodeproto.ManagedInstanceID(testRoute.LocalInstanceID, "vm"), IncarnationID: "target-vmm", ExecutionEpoch: 1},
	}
	src := ep
	src.WorkerID, src.OwnerEpoch = source.WorkerID, 1
	ticket := rt.MigrationTicket{ID: "migration-test", MachineID: "machine", Mode: rt.MigrationLive, Source: src, Target: ep}
	step := nodeproto.MigrationStep{Request: rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationPreflightTarget}, TicketDigest: ticket.Digest()}
	route := Route{Adapter: &fakeRuntime{}, Reader: ep.ReaderID, Worker: wc.Client{Socket: "/missing-worker.sock", Bundle: ep.BundleDigest}}
	route.LoadManifest = func() (json.RawMessage, error) { return nil, rt.ErrConflict }
	journal := testState(t, filepath.Join(t.TempDir(), "node"), testAuthority)
	gateway, err := New(testAuthority, map[nodeproto.Route]Route{testRoute: route}, journal)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := gateway.TLSConfig(destination, ca.roots, controllerPin)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(gateway.Handler(controllerPin))
	server.TLS = tlsConfig
	server.StartTLS()
	t.Cleanup(server.Close)
	admission, err := gateway.issueMigrationPermit(context.Background(), testRoute, route,
		nodeproto.MigrationPermitRequest{Step: step, Source: source, SourcePin: sourcePin, Round: 1})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(admission)
	if err != nil {
		t.Fatal(err)
	}
	var precopy nodeproto.MigrationAdmission[nodeproto.MigrationPrecopyRoundSummary]
	if err := decodeJSON(bytes.NewReader(raw), &precopy); err != nil || precopy.Permit == nil || precopy.Result != nil {
		t.Fatalf("invalid pre-copy grant %+v: %v", precopy, err)
	}
	plan := nodeproto.MigrationSend{Step: step, Target: testAuthority, TargetPin: destPin,
		Origin: server.URL, Permit: *admission.Permit, Round: 1}
	for _, row := range []struct {
		name  string
		cert  tls.Certificate
		round uint32
		code  string
	}{
		{"enrolled source", signer, 1, nodeproto.CodeConflict},
		{"different round", signer, 2, nodeproto.CodeAuthority},
		{"different key", impostor, 1, nodeproto.CodeAuthority},
	} {
		t.Run(row.name, func(t *testing.T) {
			client, err := migrationPeerClient(plan, row.cert)
			if err != nil {
				t.Fatal(err)
			}
			_, err = sendMigrationData(context.Background(), client, plan, nodeproto.MigrationPrecopyReceivePath,
				nodeproto.MigrationPrecopyRoundRequest{Step: step, Round: row.round}, strings.NewReader(""))
			var failure *nodeproto.Failure
			if !errors.As(err, &failure) || failure.Code != row.code {
				t.Fatalf("wire error = %v, want %s", err, row.code)
			}
		})
	}
}

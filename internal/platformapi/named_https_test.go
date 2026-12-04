package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func TestNamedHTTPSAddressesSelectIndependentServicePorts(t *testing.T) {
	ctx := t.Context()
	s, mid, exec := testIngressServer(t)
	exec("UPDATE machines SET name='Demo' WHERE id=?", mid)
	add := func(label, id string, port uint16) service {
		t.Helper()
		j := &lifecycle.Job{Op: registry.Operation{ID: id, MachineID: mid, Request: lifecycle.JSON(serviceEdit{
			Name: label, Protocol: "http", GuestPort: port,
		})}}
		v, err := s.requestedService(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DB.Write(ctx, func(tx *sql.Tx) error { return s.insertService(ctx, tx, v, true) }); err != nil {
			t.Fatal(err)
		}
		return v
	}
	api := add("API", "op_api", 8000)
	web := add("web", "op_web", 8080)
	check := func(v service, host string, port uint16) {
		t.Helper()
		got, err := s.httpServiceForHost(ctx, host)
		if err != nil || got.ID != v.ID || got.PublicHost != host || got.GuestPort != port {
			t.Fatalf("host %s: %+v %v", host, got, err)
		}
		if string(lifecycle.JSON(got.Auth)) != string(json.RawMessage(`{"private":true}`)) {
			t.Fatalf("named service unexpectedly public: %+v", got.Auth)
		}
	}
	check(api, "api.demo.apps.example.test", 8000)
	check(web, "web.demo.apps.example.test", 8080)
	exec("UPDATE services SET guest_port=9000,revision=revision+1 WHERE id=?", api.ID)
	check(api, "api.demo.apps.example.test", 9000)
	check(web, "web.demo.apps.example.test", 8080)
	if _, ok := s.publishedNamedHTTPS(context.Background(), "unallocated.demo.apps.example.test"); ok {
		t.Fatal("unknown host accepted for managed TLS issuance")
	}
}

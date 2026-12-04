package platformapi

import (
	"context"
	"encoding/json"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
)

func TestVMRestoreSpecPreservesLaunchSettingsAndMergesPrivateNetworks(t *testing.T) {
	server := &Server{}
	owner := auth.Principal{InstallationOwner: true, ID: "test-owner", Scope: auth.Scope{Access: auth.AccessManage}}
	base := json.RawMessage(`{"resources":{"cpu_count":4},"network":{"network_id":"captured-uplink"},"future":{"keep":7},
	  "environment":{"revision":8,"env":{"FOO":"base","GREETING":"hi"}},
	  "product_spec_capture":{"spec":{"version":1,"env":{"FOO":"base"},"isolated":true,"networks":["previous"]}}}`)
	for _, tc := range []struct {
		name, fields string
		network      string
	}{
		{"inherit", `"env":{"FOO":"new"}`, "previous"},
		{"clear", `"env":{"FOO":"new"},"networks":[],"isolated":false`, ""},
		{"replace", `"env":{"FOO":"new"},"networks":["Other"]`, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := copyRequest{Spec: json.RawMessage(`{"version":1,` + tc.fields + `}`)}
			merged, err := server.mergeRestoreMachineSpec(context.Background(), owner, body, "fixture", base, true)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Product registry.MachineSpecCapture `json:"product_spec_capture"`
				Future  map[string]int              `json:"future"`
				Network map[string]string           `json:"network"`
			}
			if err := json.Unmarshal(merged, &got); err != nil {
				t.Fatal(err)
			}
			nets := got.Product.Spec.Networks
			if (tc.network == "" && len(nets) != 0) || (tc.network != "" && (len(nets) != 1 || nets[0] != tc.network)) {
				t.Fatalf("networks = %v, expected %q", nets, tc.network)
			}
			if got.Future["keep"] != 7 || got.Network["network_id"] != "captured-uplink" || got.Product.Spec.Isolated == nil || !*got.Product.Spec.Isolated {
				t.Fatal(string(merged))
			}
			config, err := environment.FromSpec(merged)
			if err != nil || config == nil || config.Env["FOO"] != "new" || config.Env["GREETING"] != "hi" || config.Revision != 1 {
				t.Fatal(config, err)
			}
		})
	}
	for _, spec := range []string{`{"version":1,"size":{"cpu_count":2}}`, `{"version":1,"version":1}`, `{"env":{"FOO":"new"}}`} {
		if _, err := server.mergeRestoreMachineSpec(context.Background(), owner, copyRequest{Spec: json.RawMessage(spec)}, "fixture", base, true); err == nil {
			t.Fatalf("invalid restore spec accepted: %s", spec)
		}
	}
}

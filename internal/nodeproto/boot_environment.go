package nodeproto

import rt "sandbox-platform/internal/runtime"

const SubmitBootEnvironmentPath = Prefix + "/operations/boot-environment"

// Byte slices use base64 on this bounded control RPC. The commitment and
// launch metadata are the only material retained by the Node journal.
type BootEnvironment struct {
	Launch      rt.LaunchSubmission       `json:"launch"`
	Environment rt.BootEnvironmentAttempt `json:"environment"`
	Nonce       string                    `json:"nonce"`
	Values      map[string][]byte         `json:"values"`
}

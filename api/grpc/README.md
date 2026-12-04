# Public gRPC

Generate a client from [platform.proto](v1/platform.proto). Call
`deepfork.platform.v1.PlatformService` on the platform's HTTPS management
address using HTTP/2 and the same bearer API token used by the REST API.

Get the current control epoch with `GetControl` before starting a command.
Supply an idempotency key and keep both values if you have to retry that
request. Use `StreamExecOutput` to read command output. Save each message's
`next_cursor` to reconnect and continue. The `gap` field reports discarded
bytes when that cursor falls outside the retained output.

Errors use gRPC status codes. Where the REST API supplies a structured
error, the gRPC error also carries a `google.rpc.ErrorInfo` containing
the platform code, request ID, effect, and retry guidance.

Regenerate the Go files from the repository root with protoc and the
`protoc-gen-go` (1.36.11) and `protoc-gen-go-grpc` (1.6.2) plugins.

```sh
protoc --go_out=paths=source_relative:. --go-grpc_out=paths=source_relative:. api/grpc/v1/platform.proto
```

Run the optional Guest contract against a disposable running machine with
`go test ./internal/platformapi -run '^TestPublicGRPCLiveGuest$' -v`. Set
`GRPC_TEST_ADDRESS` to the management host and port, `GRPC_TEST_MACHINE` to
the machine ID, `GRPC_TEST_CA` to the PEM trust root, and `GRPC_TEST_TOKEN` to
a bearer token for the machine with Exec access. Set `GRPC_TEST_SERVER_NAME`
when the certificate name differs from the dial address.

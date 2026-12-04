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

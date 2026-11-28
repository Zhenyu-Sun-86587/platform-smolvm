package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpFileV2Path struct {
	Path      string `json:"path,omitempty" jsonschema:"Absolute Guest path"`
	PathBytes string `json:"path_bytes,omitempty" jsonschema:"Base64-encoded absolute Guest path, including non-UTF-8 names"`
}

func (p mcpFileV2Path) query() url.Values {
	q := make(url.Values)
	if p.Path != "" {
		q.Set("path", p.Path)
	}
	if p.PathBytes != "" {
		q.Set("path_bytes", p.PathBytes)
	}
	return q
}

type mcpFileV2View struct {
	View         string `json:"view,omitempty" jsonschema:"live or saved"`
	ViewID       string `json:"view_id,omitempty" jsonschema:"Pin to the view_id returned by saved list"`
	SnapshotID   string `json:"snapshot_id,omitempty"`
	SnapshotName string `json:"snapshot_name,omitempty" jsonschema:"Snapshot name or fixed NAME@VERSION"`
}

func (v mcpFileV2View) query(q url.Values) {
	for key, value := range map[string]string{
		"view": v.View, "view_id": v.ViewID, "snapshot_id": v.SnapshotID, "snapshot_name": v.SnapshotName,
	} {
		if value != "" {
			q.Set(key, value)
		}
	}
}

func (v mcpFileV2View) source() string {
	if v.View == "saved" || v.ViewID != "" || v.SnapshotID != "" || v.SnapshotName != "" {
		return "saved-v2"
	}
	return "live-v2"
}

type mcpFileV2Operation struct {
	mcpFileV2Path
	Operation        string `json:"operation" jsonschema:"mkdir, remove, copy, or rename"`
	Destination      string `json:"destination,omitempty"`
	DestinationBytes string `json:"destination_bytes,omitempty"`
	Recursive        bool   `json:"recursive,omitempty"`
	Overwrite        string `json:"overwrite,omitempty" jsonschema:"reject or replace"`
}

func (c *client) registerMCPFileV2Tools(server *mcp.Server) {
	base := func(machine string) string { return res("machines", machine) + "/files/v2/" }
	mcp.AddTool(server, &mcp.Tool{Name: "inspect_files_v2", Description: "Probe file capabilities or use v2 list, stat, exists or realpath. Saved listing returns a view_id for subsequent reads. Use path_bytes for non-UTF-8 paths."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpFileV2Path
			mcpFileV2View
			mcpPage
			Method string `json:"method"`
			Follow *bool  `json:"follow,omitempty" jsonschema:"Follow the final symlink on stat or exists"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			q := in.mcpFileV2Path.query()
			in.mcpFileV2View.query(q)
			switch in.Method {
			case "list":
				if in.Limit > 200 {
					return nil, nil, errors.New("provide a page limit between 1 and 200")
				}
				page, err := in.mcpPage.query()
				if err != nil {
					return nil, nil, err
				}
				for key, value := range page {
					q[key] = value
				}
			case "stat", "exists":
				if in.Follow != nil {
					q.Set("follow", strconv.FormatBool(*in.Follow))
				}
			case "capabilities", "realpath":
			default:
				return nil, nil, errors.New("choose capabilities, list, stat, exists or realpath")
			}
			return c.mcpGet(ctx, base(in.MachineID)+in.Method+"?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "apply_file_operation_v2", Description: "Create a directory, remove, copy or rename a live path. Return the receipt for the original operation."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpWriteIntent
			mcpFileV2Operation
			Revision int64 `json:"revision" jsonschema:"Current machine revision"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Revision < 1 {
				return nil, nil, errors.New("provide the current machine revision")
			}
			return c.mcpRequest(ctx, http.MethodPost, base(in.MachineID)+"operations", in.mcpFileV2Operation, in.mcpWriteIntent, in.Revision)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_file_v2", Description: "Read a live or saved file range up to 1 MiB at any supported byte offset. Use a saved view_id to pin multi-page reads."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpFileV2Path
			mcpFileV2View
			Offset int64 `json:"offset,omitempty"`
			Length int   `json:"length,omitempty" jsonschema:"Bytes to return, 1 to 1048576 (default 65536)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Offset < 0 || in.Length < 0 || in.Length > mcpFileWindow {
				return nil, nil, errors.New("provide a nonnegative offset and a length up to 1 MiB")
			}
			if in.Length == 0 {
				in.Length = 65536
			}
			q := in.mcpFileV2Path.query()
			in.mcpFileV2View.query(q)
			q.Set("offset", strconv.FormatInt(in.Offset, 10))
			q.Set("length", strconv.Itoa(in.Length+1))
			r, err := c.request(ctx, http.MethodGet, base(in.MachineID)+"read?"+q.Encode(), nil, nil)
			if err != nil {
				return mcpRequestError(err, http.MethodGet, "", mcpWriteIntent{}, 0, "")
			}
			defer r.Body.Close()
			data, err := io.ReadAll(io.LimitReader(r.Body, int64(in.Length)+2))
			if err != nil {
				return nil, nil, err
			}
			if len(data) > in.Length+1 {
				return nil, nil, errors.New("platform response exceeded the requested file range")
			}
			digest := r.Trailer.Get("X-Content-SHA256")
			if digest == "" {
				digest = r.Header.Get("X-Content-SHA256")
			}
			if digest != "" && digest != fmt.Sprintf("%x", sha256.Sum256(data)) {
				return nil, nil, errors.New("file range digest does not match the platform response")
			}
			complete := len(data) <= in.Length
			data = data[:min(len(data), in.Length)]
			return nil, mcpResult{"offset": in.Offset, "next_offset": in.Offset + int64(len(data)),
				"complete": complete, "data_base64": base64.StdEncoding.EncodeToString(data), "source": in.mcpFileV2View.source()}, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "write_file_v2", Description: "Commit up to 1 MiB of decoded live file data with its SHA-256 digest and explicit overwrite policy."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpWriteIntent
			mcpFileV2Path
			Data      string `json:"data_base64"`
			Revision  int64  `json:"revision" jsonschema:"Current machine revision"`
			Overwrite string `json:"overwrite,omitempty" jsonschema:"reject or replace"`
			Follow    bool   `json:"follow,omitempty" jsonschema:"Follow the final symlink before writing"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Revision < 1 || in.ControlEpoch == "" || in.IdempotencyKey == "" {
				return nil, nil, errors.New("provide the current machine revision, control epoch and stable idempotency key")
			}
			if len(in.Data) > base64.StdEncoding.EncodedLen(mcpFileWindow) {
				return nil, nil, errors.New("file exceeds the 1 MiB MCP write limit")
			}
			data, err := base64.StdEncoding.Strict().DecodeString(in.Data)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid data_base64: %w", err)
			}
			if len(data) > mcpFileWindow {
				return nil, nil, errors.New("file exceeds the 1 MiB MCP write limit")
			}
			q := in.mcpFileV2Path.query()
			if in.Overwrite != "" {
				q.Set("overwrite", in.Overwrite)
			}
			if in.Follow {
				q.Set("follow", "true")
			}
			return c.mcpWriteFileV2(ctx, base(in.MachineID)+"write?"+q.Encode(), in.mcpWriteIntent, in.Revision, data)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "file_transfer_v2", Description: "Observe or cancel an original live file v2 transfer by ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			TransferID   string `json:"transfer_id"`
			Cancel       bool   `json:"cancel,omitempty"`
			ControlEpoch string `json:"control_epoch,omitempty" jsonschema:"Current control epoch for cancellation"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.TransferID == "" {
				return nil, nil, errors.New("provide the original file transfer ID")
			}
			path := base(in.MachineID) + res("transfers", in.TransferID)
			if in.Cancel {
				if in.ControlEpoch == "" {
					return nil, nil, errors.New("provide the current control epoch to cancel a transfer")
				}
				headers := make(http.Header)
				headers.Set("If-Control-Epoch", in.ControlEpoch)
				return c.mcpFileV2Receipt(ctx, http.MethodDelete, path, nil, headers, mcpWriteIntent{}, 0)
			}
			return c.mcpGet(ctx, path)
		})
}

func (c *client) mcpWriteFileV2(ctx context.Context, path string, intent mcpWriteIntent, revision int64, data []byte) (*mcp.CallToolResult, mcpResult, error) {
	headers := http.Header{}
	headers.Set("Content-Type", "application/octet-stream")
	headers.Set("If-Control-Epoch", intent.ControlEpoch)
	headers.Set("Idempotency-Key", intent.IdempotencyKey)
	headers.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
	headers.Set("X-File-Size", strconv.Itoa(len(data)))
	headers.Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256(data)))
	return c.mcpFileV2Receipt(ctx, http.MethodPut, path, bytes.NewReader(data), headers, intent, revision)
}

func (c *client) mcpFileV2Receipt(ctx context.Context, method, path string, body io.Reader, headers http.Header, intent mcpWriteIntent, revision int64) (*mcp.CallToolResult, mcpResult, error) {
	r, err := c.request(ctx, method, path, body, headers)
	if err != nil {
		return mcpRequestError(err, method, path, intent, revision, "")
	}
	defer r.Body.Close()
	var receipt mcpResult
	decoder := json.NewDecoder(io.LimitReader(r.Body, mcpMaxResult))
	decoder.UseNumber()
	if err := decoder.Decode(&receipt); err != nil {
		return mcpRequestError(err, method, path, intent, revision, r.Header.Get("Location"))
	}
	return nil, receipt, nil
}

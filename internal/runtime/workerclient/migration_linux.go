package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
)

// MigrationStep is reserved for the Node's Worker administrator. The ticket
// remains opaque here because runtime owns its wire schema and imports us.
func (c Client) MigrationStep(ctx context.Context, input any, stream *os.File, id string) (json.RawMessage, error) {
	request := request{Method: "MachineMigrationStep", Payload: input}
	if stream != nil {
		request.Descriptors = []descriptor{{ResourceID: id, Role: migrationClosureStream}}
	}
	result, _, err := c.call(ctx, request, stream, nil)
	return result, err
}

const migrationClosureStream = "migration_closure_stream"
const migrationPrecopyStream = "migration_precopy_stream"

func (c Client) MigrationPrecopyRound(ctx context.Context, input any, stream *os.File, migrationID string) (json.RawMessage, error) {
	req := request{
		Method:      "MigrationPrecopyRound",
		Payload:     input,
		Descriptors: []descriptor{{ResourceID: migrationID, Role: migrationPrecopyStream}},
	}
	raw, _, err := c.call(ctx, req, stream, nil)
	return raw, err
}

func (c Client) ReceiveMigrationPrecopy(ctx context.Context, input any, stream *os.File, migrationID string) (json.RawMessage, error) {
	req := request{
		Method:      "ReceiveMigrationPrecopy",
		Payload:     input,
		Descriptors: []descriptor{{ResourceID: migrationID, Role: migrationPrecopyStream}},
	}
	raw, _, err := c.call(ctx, req, stream, nil)
	return raw, err
}

func (c Client) MigrationPrecopyAbort(ctx context.Context, input any) error {
	_, _, err := c.call(ctx, request{Method: "MigrationPrecopyAbort", Payload: input}, nil, nil)
	return err
}

func (c Client) OpenMigrationTemplateRoot(ctx context.Context, input any, id string) (*os.File, int64, error) {
	raw, file, err := c.call(ctx, request{Method: "OpenMigrationTemplateRoot", Payload: input}, nil,
		&descriptor{ResourceID: id, Role: "migration_template_root"})
	if err != nil {
		return nil, 0, err
	}
	var receipt struct {
		ID    string `json:"generation_id"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.ID != id || receipt.Bytes <= 0 || !readOnlyFile(file) {
		_ = file.Close()
		return nil, 0, errors.New("Worker migration template descriptor or scope differs")
	}
	return file, receipt.Bytes, nil
}

func (c Client) LiveCutFile(ctx context.Context, input any, id, member string) (*os.File, string, int64, error) {
	method, role := "OpenLiveMigrationCut", "migration_cut_manifest"
	if member != "" {
		method, role = "ReadLiveMigrationCutMember", "migration_cut_member"
	}
	data, f, err := c.call(ctx, request{Method: method, Payload: input}, nil, &descriptor{ResourceID: id, Role: role})
	if err != nil {
		return nil, "", 0, err
	}
	var r struct {
		ID     string `json:"migration_id"`
		Name   string `json:"member"`
		Digest string `json:"manifest_digest"`
		Size   int64  `json:"bytes"`
	}
	if json.Unmarshal(data, &r) != nil || r.ID != id || r.Name != member || r.Size < 0 || !readOnlyFile(f) {
		f.Close()
		return nil, "", 0, errors.New("Worker live cut descriptor differs from the requested migration or member")
	}
	return f, r.Digest, r.Size, nil
}

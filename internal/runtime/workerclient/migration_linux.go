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
	return c.migrationPrecopy(ctx, "MigrationPrecopyRound", input, stream, migrationID)
}

func (c Client) ReceiveMigrationPrecopy(ctx context.Context, input any, stream *os.File, migrationID string) (json.RawMessage, error) {
	return c.migrationPrecopy(ctx, "ReceiveMigrationPrecopy", input, stream, migrationID)
}

func (c Client) migrationPrecopy(ctx context.Context, method string, input any, stream *os.File, migrationID string) (json.RawMessage, error) {
	req := request{
		Method:      method,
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

func (c Client) OpenMigrationStream(ctx context.Context, source any, roots []string, id string, fullRAM bool) (*os.File, string, error) {
	input := struct {
		Source  any      `json:"source"`
		Roots   []string `json:"roots,omitempty"`
		FullRAM bool     `json:"full_ram,omitempty"`
	}{source, roots, fullRAM}
	raw, file, err := c.call(ctx, request{Method: "OpenMigrationStream", Payload: input}, nil,
		&descriptor{ResourceID: id, Role: migrationClosureStream})
	if err != nil {
		return nil, "", err
	}
	var receipt struct {
		ID     string `json:"migration_id"`
		Digest string `json:"manifest_digest"`
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeSocket == 0 || json.Unmarshal(raw, &receipt) != nil || receipt.ID != id {
		file.Close()
		return nil, "", errors.New("Worker migration stream or scope differs")
	}
	return file, receipt.Digest, nil
}

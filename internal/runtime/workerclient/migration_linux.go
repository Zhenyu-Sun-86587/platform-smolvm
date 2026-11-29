package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
)

// MigrationStep is reserved for the Node's Worker administrator. The ticket
// remains opaque here because runtime owns its wire schema and imports us.
func (c Client) MigrationStep(ctx context.Context, input any, closure *os.File, id string, streaming bool) (json.RawMessage, error) {
	request := request{Method: "MachineMigrationStep", Payload: input}
	if closure != nil {
		role := "closure_directory"
		if streaming {
			role = migrationClosureStream
		}
		request.Descriptors = []descriptor{{ResourceID: id, Role: role}}
	}
	result, _, err := c.call(ctx, request, closure, nil)
	return result, err
}

const migrationClosureStream = "migration_closure_stream"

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

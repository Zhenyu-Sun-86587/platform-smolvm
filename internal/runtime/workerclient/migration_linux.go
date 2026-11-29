package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
)

// MigrationStep is reserved for the Node's Worker administrator. The ticket
// remains opaque here because runtime owns its wire schema and imports us.
func (c Client) MigrationStep(ctx context.Context, input any, directory *os.File, id string) (json.RawMessage, error) {
	request := request{Method: "MachineMigrationStep", Payload: input}
	if directory != nil {
		request.Descriptors = []descriptor{{ResourceID: id, Role: "closure_directory"}}
	}
	result, _, err := c.call(ctx, request, directory, nil)
	return result, err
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

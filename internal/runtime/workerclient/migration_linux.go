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

func (c Client) QueryMigrationPrecopy(ctx context.Context, migrationID string) (map[string]string, error) {
	all := make(map[string]string)
	var after string
	for page := 0; page < 512; page++ {
		payload := map[string]any{"migration_id": migrationID, "limit": 256}
		if after != "" {
			payload["after"] = after
		}
		raw, _, err := c.call(ctx, request{Method: "QueryMigrationPrecopy", Payload: payload}, nil, nil)
		if err != nil {
			return nil, err
		}
		var reply struct {
			MigrationID string            `json:"migration_id"`
			Chunks      map[string]string `json:"chunks"`
			NextAfter   string            `json:"next_after"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil || reply.MigrationID != migrationID {
			return nil, errors.New("Worker precopy query response is invalid")
		}
		for k, v := range reply.Chunks {
			all[k] = v
		}
		if reply.NextAfter == "" || reply.NextAfter == after {
			break
		}
		after = reply.NextAfter
	}
	return all, nil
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

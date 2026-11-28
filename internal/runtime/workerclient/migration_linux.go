package workerclient

import (
	"context"
	"encoding/json"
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

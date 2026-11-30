package runtime

import "context"

// OperationChange identifies a verified Worker operation and the last observed
// revision. Migration can also carry a cursor covering its related durable rows.
type OperationChange struct {
	OperationID     string        `json:"operation_id"`
	InstanceID      string        `json:"instance_id"`
	Revision        int64         `json:"after_revision"`
	MigrationCursor string        `json:"after_migration_cursor,omitempty"`
	Fork            *ForkChange   `json:"after_fork,omitempty"`
	Access          *AccessChange `json:"after_access,omitempty"`
}

type AccessChange struct {
	Principal string `json:"principal"`
	WakeStage string `json:"wake_stage"`
}

type ForkChange struct {
	SourceReleased  bool `json:"source_released"`
	SettledChildren int  `json:"settled_children"`
}

// OperationWaiter is optional. Its reply is only a hint to query the operation
// again. It never proves a receipt, execution, publication or owner decision.
type OperationWaiter interface {
	WaitOperationChange(context.Context, OperationChange) (bool, error)
}

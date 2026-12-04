package platformapi

import (
	"errors"
	"testing"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/agentsindex"
	"sandbox-platform/internal/registry"
)

func TestBoxdAgentResumeStatusRequiresAProtocolReceipt(t *testing.T) {
	if _, err := agentResumePhase(agents.Response{}, nil); !errors.Is(err, errAgentResumeProtocol) {
		t.Fatalf("empty recovery status: %v", err)
	}
	if _, err := agentResumePhase(agents.Response{Session: &agents.Session{}}, nil); !errors.Is(err, errAgentResumeProtocol) {
		t.Fatalf("missing recovery phase: %v", err)
	}
	transient := errors.New("unreachable")
	if _, err := agentResumePhase(agents.Response{}, transient); !errors.Is(err, transient) {
		t.Fatalf("transport status: %v", err)
	}
	for _, want := range []string{"idle", "running", "starting", "failed", "dormant"} {
		phase, err := agentResumePhase(agents.Response{Session: &agents.Session{State: want}}, nil)
		if err != nil || phase != want {
			t.Fatalf("recovery status %q became %q: %v", want, phase, err)
		}
	}
}

func TestBoxdAgentStatusLeavesTheReplacementWithItsOwningOperation(t *testing.T) {
	binding := registry.Binding{ExecutionEpoch: 12}
	record := agentsindex.Record{
		Session:           agentsindex.Session{ID: "agent_test", TaskID: "task_original", State: "dormant", ExecutionEpoch: 12},
		ResumeOperationID: "op_replacement", ResumeEpoch: 12,
	}
	if !agentReplacementPending(record, binding) {
		t.Fatal("dormant session lost its pending replacement")
	}
	// The status GET cannot call the new session socket on behalf of the
	// old Task while the replacement operation is still finalizing.
	server := &Server{}
	observed := server.refreshAgentStatus(t.Context(), record, binding)
	if observed.TaskID != record.TaskID || observed.State != "dormant" {
		t.Fatalf("old Task received replacement status: %+v", observed)
	}
	record.TaskID = "task_replacement"
	if agentReplacementPending(record, binding) {
		t.Fatal("the replacement remained pending after adopting its Task")
	}
}

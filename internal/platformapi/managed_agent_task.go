package platformapi

import (
	"context"
	"encoding/json"
	"path/filepath"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

func (s *Server) prepareManagedAgentTask(ctx context.Context, binding registry.Binding, submitted, resolved map[string]string) (*tasks.ManagedPayload, error) {
	var cfg agents.Config
	if json.Unmarshal([]byte(submitted[agents.ConfigEnv]), &cfg) != nil || cfg.MachineID != binding.MachineID || binding.ExecutionEpoch < 1 {
		return nil, registry.ErrGeneration
	}
	row, err := s.agentIndex().Get(ctx, cfg.SessionID)
	if err != nil {
		return nil, err
	}
	if row.MachineID != binding.MachineID || row.BindingID != binding.ID || row.BindingGeneration != binding.Generation {
		return nil, registry.ErrGeneration
	}
	cfg.ExecutionEpoch = binding.ExecutionEpoch
	cfg.BindingNonce = binding.ID
	delete(resolved, agents.ModelKeyEnv)
	delete(resolved, agents.ACPProfileEnv)
	if s.accounts != nil && accounts.ValidProvider(accounts.Model, cfg.Harness) {
		profileSession := cfg.SessionID
		if cfg.BranchSourceSessionID != "" {
			profileSession = cfg.BranchSourceSessionID
		}
		profile := filepath.Join(agents.StateDir, profileSession, "codex")
		launch, err := s.accounts.ModelConfig(ctx, accounts.Choice{Kind: accounts.Model,
			Provider: cfg.Harness, MachineID: cfg.MachineID, AccountID: cfg.AccountID, Guest: cfg.GuestAccount}, profile, resolved)
		if err != nil {
			return nil, accountError(err)
		}
		for key, value := range launch.Env {
			resolved[key] = value
		}
		cfg.AccountID = ""
		if launch.Source == "guest" {
			if err := s.useAgentSubscription(ctx, row.PrincipalID, binding, cfg.Harness, resolved); err != nil {
				return nil, err
			}
		}
		if launch.Account != nil {
			cfg.AccountID = launch.Account.ID
			// Account-scoped directories retain the transcript across provider
			// restarts and successive VM branches.
			profile := filepath.Join(agents.StateDir, "model-accounts", cfg.AccountID, cfg.Harness)
			switch cfg.Harness {
			case "claude":
				resolved["CLAUDE_CONFIG_DIR"] = profile
			case "antigravity":
				resolved["HOME"] = profile
				resolved[agents.ACPProfileEnv] = profile
			}
		}
		if cfg.Harness == "codex" && launch.RPCParams["apiKey"] != "" {
			resolved[agents.ModelKeyEnv] = launch.RPCParams["apiKey"]
		}
	}
	// The sealed acceptance record is authoritative for the adapter
	// configuration. Guest-bound identity comes from the actual execution.
	spec, err := agents.TaskSpec(cfg)
	if err != nil {
		return nil, registry.ErrInvalid
	}
	resolved[agents.ConfigEnv] = spec.Env[agents.ConfigEnv]
	if s.bridge != nil && row.SourceDeviceID != "" && row.SourceCredentialID != "" {
		proof, err := s.agentBridgeSourceProof(row.ID, row.SourceCredentialID, binding)
		if err != nil {
			return nil, err
		}
		resolved[bridgeSourceEnv] = proof
	}
	return &tasks.ManagedPayload{SessionID: cfg.SessionID, OwnerEpoch: cfg.OwnerEpoch}, nil
}

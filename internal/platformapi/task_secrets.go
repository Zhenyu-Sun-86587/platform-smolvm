package platformapi

import (
	"crypto/cipher"
	"encoding/json"

	"sandbox-platform/internal/sealed"
)

func (s *Server) taskEnvCipher(create bool) (cipher.AEAD, error) {
	return sealed.New(s.Config.StateDir).TaskCipher(create)
}

func (s *Server) storeEnv(env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	return sealed.New(s.Config.StateDir).PutTaskEnv(raw)
}

type storedTask struct {
	taskRequest
	EnvDigest         string `json:"env_digest,omitempty"`
	ManagedAgent      bool   `json:"managed_agent,omitempty"`
	AgentResumeEpoch  int64  `json:"agent_resume_epoch,omitempty"`
	ManagedAutomation string `json:"managed_automation,omitempty"`
}

func (s *Server) loadTask(raw json.RawMessage) (taskRequest, error) {
	var req storedTask
	if err := json.Unmarshal(raw, &req); err != nil {
		return req.taskRequest, err
	}
	req.taskRequest.managedAgent = req.ManagedAgent
	req.taskRequest.agentResumeEpoch = req.AgentResumeEpoch
	req.taskRequest.managedAutomation = req.ManagedAutomation
	if req.EnvDigest == "" {
		return req.taskRequest, nil
	}
	body, err := sealed.New(s.Config.StateDir).OpenTaskEnv(req.EnvDigest)
	if err != nil {
		return req.taskRequest, err
	}
	defer clear(body)
	err = json.Unmarshal(body, &req.Env)
	return req.taskRequest, err
}

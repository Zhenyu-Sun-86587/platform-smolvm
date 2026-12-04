package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

type agentAction struct {
	apply func(context.Context, *sql.Tx) (any, error)
	after func(context.Context) (any, error)
}

func agentValue(v any) agentAction {
	return agentAction{apply: func(context.Context, *sql.Tx) (any, error) { return v, nil }}
}

func (s *Server) agentAccountRoute(pattern string, run handler) {
	s.route(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if p.OrganizationID == "" || p.OrganizationKey {
			return auth.ErrForbidden
		}
		return run(w, r, p)
	})
}

func (s *Server) agentAuthRoutes() {
	const accounts = "/v1/agent-accounts"
	const machine = "/v1/machines/{machine}/agent-auth"
	s.agentAccountRoute("GET "+accounts, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionRead, ""); err != nil {
			return err
		}
		items := []agentauth.Summary{}
		for _, provider := range agentauth.Providers {
			item, err := s.agentVault.ForOrganization(p.OrganizationID).Summary(r.Context(), s.DB.ReadDB(), p.ID, provider)
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		return write(w, 200, map[string]any{"items": items})
	})
	s.agentAccountRoute("GET "+machine, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, id); err != nil {
			return err
		}
		targets, err := s.agentTargets(r.Context(), p.OrganizationID, p.ID, id)
		if err != nil {
			return err
		}
		items, err := s.agentMachineStatuses(r.Context(), p.OrganizationID, p.ID, targets[0])
		if err != nil {
			return err
		}
		return write(w, 200, map[string]any{"machine_id": id, "items": items})
	})
	for _, route := range []struct{ pattern, action string }{
		{"POST " + accounts + "/{provider}/start", "start"}, {"POST " + accounts + "/{provider}/complete", "complete"}, {"POST " + accounts + "/{provider}/poll", "poll"},
		{"PATCH " + accounts + "/{provider}", "patch"}, {"POST " + accounts + "/{provider}/sync", "sync"}, {"DELETE " + accounts + "/{provider}", "delete"}, {"POST " + machine + "/sync", "machine-sync"},
	} {
		s.agentAccountRoute(route.pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			return s.agentMutation(w, r, p, route.action)
		})
	}
}

type agentRequest struct {
	agentauth.CompleteInput
	MachineID string `json:"machine_id,omitempty"`
	Provider  string `json:"provider,omitempty"`
}

func decodeAgentRequest(r *http.Request, action string) (in agentRequest, err error) {
	switch action {
	case "complete":
		err = decode(r, &in.CompleteInput)
	case "start":
		var body struct {
			Method string `json:"method"`
		}
		err = decode(r, &body)
		in.Method = body.Method
	case "poll":
		var body struct {
			FlowID string `json:"flow_id"`
			Auto   *bool  `json:"auto_sync,omitempty"`
		}
		err = decode(r, &body)
		in.FlowID, in.AutoSync = body.FlowID, body.Auto
	case "patch":
		var body struct {
			Auto *bool `json:"auto_sync"`
		}
		err = decode(r, &body)
		in.AutoSync = body.Auto
	case "sync":
		var body struct {
			MachineID string `json:"machine_id,omitempty"`
		}
		err = decode(r, &body)
		in.MachineID = body.MachineID
	case "machine-sync":
		var body struct {
			Provider string `json:"provider,omitempty"`
		}
		err = decode(r, &body)
		in.Provider = body.Provider
	case "delete":
		err = decode(r, &struct{}{})
	default:
		err = registry.ErrInvalid
	}
	return in, err
}

func (s *Server) agentMutation(w http.ResponseWriter, r *http.Request, p auth.Principal, action string) error {
	// Machine-scoped credentials cannot export a principal's account secrets.
	if err := p.Authorize(auth.ActionManage, ""); err != nil {
		return err
	}
	provider := r.PathValue("provider")
	if action != "machine-sync" && !slices.Contains(agentauth.Providers, provider) {
		return registry.ErrNotFound
	}
	in, err := decodeAgentRequest(r, action)
	if err != nil {
		return err
	}
	ctx := r.Context()
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+p.ID)
	if err != nil {
		return err
	}
	defer unlock()
	raw, err := json.Marshal(struct {
		OrganizationID string       `json:"organization_id"`
		Input          agentRequest `json:"input"`
	}{p.OrganizationID, in})
	if err != nil {
		return err
	}
	hash, err := s.agentVault.Secrets.Fingerprint(raw)
	if err != nil {
		return err
	}
	env := envelope(r, p, hash)
	prior, found, err := s.DB.CheckMutation(ctx, env)
	if err != nil {
		return err
	}
	aad := "agent-receipt/" + p.ID + "/" + env.Epoch + "/" + env.Scope + "/" + env.Key
	if found {
		var encrypted []byte
		if err = json.Unmarshal(prior, &encrypted); err != nil {
			return err
		}
		body, err := s.agentVault.Secrets.DecryptRecord(aad, encrypted)
		if err != nil {
			return err
		}
		return write(w, 200, json.RawMessage(body))
	}
	plan, interval, err := s.planAgentAction(ctx, p.OrganizationID, p.ID, provider, r.PathValue("machine"), action, in)
	if errors.Is(err, agentauth.ErrPending) {
		return write(w, 202, map[string]any{"status": "pending", "interval": interval})
	}
	if errors.Is(err, agentauth.ErrProvider) {
		return write(w, 502, map[string]any{"error": map[string]string{"code": "AGENT_AUTH_PROVIDER_ERROR", "message": err.Error()}})
	}
	if errors.Is(err, agentauth.ErrConfiguration) {
		return write(w, 503, map[string]any{"error": map[string]string{"code": "AGENT_AUTH_CONFIGURATION_REQUIRED", "message": err.Error()}})
	}
	if err != nil {
		return err
	}
	sealReply := func(body any) (json.RawMessage, json.RawMessage, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		encrypted, err := s.agentVault.Secrets.EncryptRecord(aad, raw)
		if err != nil {
			return nil, nil, err
		}
		cached, err := json.Marshal(encrypted)
		return raw, cached, err
	}
	var cached json.RawMessage
	body, _, err := s.DB.Mutate(ctx, env, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		result, err := plan.apply(ctx, tx)
		if err != nil {
			return registry.MutationResult{}, err
		}
		var raw json.RawMessage
		raw, cached, err = sealReply(result)
		return registry.MutationResult{Response: raw, RetryResponse: cached}, err
	})
	if err != nil {
		return err
	}
	if plan.after != nil {
		result, err := plan.after(ctx)
		if err != nil {
			return err
		}
		raw, updated, err := sealReply(result)
		if err != nil {
			return err
		}
		if err := s.DB.CompleteMutation(ctx, env, cached, updated); err != nil {
			return err
		}
		body = raw
	}
	return write(w, 200, body)
}
func (s *Server) planAgentAction(ctx context.Context, org, owner, provider, machine, action string, in agentRequest) (agentAction, int, error) {
	vault := s.agentVault.ForOrganization(org)
	var plan agentAction
	summary := func(ctx context.Context, q agentauth.DBReader) (any, error) {
		return vault.Summary(ctx, q, owner, provider)
	}
	switch action {
	case "start":
		f, err := vault.OAuth.Start(ctx, provider, in.Method)
		if err != nil {
			return plan, 0, err
		}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			return f.Start, vault.SaveFlow(ctx, tx, owner, f)
		}
	case "complete", "poll":
		var cred agentauth.Credential
		var err error
		method := in.Method
		if action == "poll" && (provider != agentauth.Codex || in.FlowID == "") {
			return plan, 0, registry.ErrInvalid
		}
		if in.FlowID != "" {
			if in.SetupToken != "" || len(in.Credentials) > 0 {
				return plan, 0, registry.ErrInvalid
			}
			f, next, err := vault.LoadFlow(ctx, owner, provider, in.FlowID)
			if err != nil {
				return plan, 0, err
			}
			if method != "" && method != f.Method || action == "poll" && f.Method != "device_code" {
				return plan, 0, registry.ErrInvalid
			}
			method = f.Method
			if method == "device_code" && (in.Code != "" || in.CallbackURL != "") {
				return plan, 0, registry.ErrInvalid
			}
			if next > time.Now().Unix() {
				return plan, int(next - time.Now().Unix()), agentauth.ErrPending
			}
			cred, err = vault.OAuth.Exchange(ctx, &f, in.CompleteInput)
			if errors.Is(err, agentauth.ErrPending) {
				if err := vault.Pending(ctx, owner, f); err != nil {
					return plan, 0, err
				}
				return plan, f.Interval, agentauth.ErrPending
			}
			if err != nil {
				return plan, 0, err
			}
		} else {
			if in.Code != "" || in.CallbackURL != "" || (in.SetupToken != "") == (len(in.Credentials) > 0) {
				return plan, 0, registry.ErrInvalid
			}
			if method == "" {
				method = "import"
				if in.SetupToken != "" {
					method = "setup_token"
				}
				in.Method = method
			}
			if action == "poll" || method != "import" && method != "setup_token" || (method == "setup_token") != (in.SetupToken != "") {
				return plan, 0, registry.ErrInvalid
			}
			cred, err = agentauth.Import(provider, in.CompleteInput)
			if err != nil {
				return plan, 0, err
			}
		}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := vault.Save(ctx, tx, owner, provider, method, cred, in.AutoSync); err != nil {
				return nil, err
			}
			return summary(ctx, tx)
		}
		plan.after = func(ctx context.Context) (any, error) {
			if _, err := s.syncAgent(ctx, org, owner, provider, "", true); err != nil {
				return nil, err
			}
			return summary(ctx, s.DB.ReadDB())
		}
	case "patch":
		if in.AutoSync == nil {
			return plan, 0, registry.ErrInvalid
		}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := tx.QueryRowContext(ctx, "UPDATE agent_accounts SET auto_sync=?,updated_at=? WHERE organization_id=? AND principal_id=? AND provider=? AND secret IS NOT NULL RETURNING 1", *in.AutoSync, time.Now().Unix(), org, owner, provider).Scan(new(int)); err != nil {
				return nil, err
			}
			return summary(ctx, tx)
		}
		if *in.AutoSync {
			plan.after = func(ctx context.Context) (any, error) {
				if _, err := s.syncAgent(ctx, org, owner, provider, "", true); err != nil {
					return nil, err
				}
				return summary(ctx, s.DB.ReadDB())
			}
		}
	case "sync":
		status, err := vault.Summary(ctx, s.DB.ReadDB(), owner, provider)
		if err != nil {
			return plan, 0, err
		}
		if !status.Connected {
			return plan, 0, registry.ErrConflict
		}
		rows, err := s.syncAgent(ctx, org, owner, provider, in.MachineID, false)
		if err != nil {
			return plan, 0, err
		}
		plan = agentValue(map[string]any{"provider": provider, "results": rows})
	case "machine-sync":
		if in.Provider != "" && !slices.Contains(agentauth.Providers, in.Provider) {
			return plan, 0, registry.ErrInvalid
		}
		targets, err := s.agentTargets(ctx, org, owner, machine)
		if err != nil {
			return plan, 0, err
		}
		for _, id := range agentauth.Providers {
			if in.Provider != "" && id != in.Provider {
				continue
			}
			account, err := vault.Summary(ctx, s.DB.ReadDB(), owner, id)
			if err != nil {
				return plan, 0, err
			}
			if account.Connected {
				if _, err := s.syncAgent(ctx, org, owner, id, machine, false); err != nil {
					return plan, 0, err
				}
			}
		}
		items, err := s.agentMachineStatuses(ctx, org, owner, targets[0])
		if err != nil {
			return plan, 0, err
		}
		plan = agentValue(map[string]any{"machine_id": machine, "items": items})
	case "delete":
		result := map[string]any{"provider": provider, "disconnected": true, "cleaned_machines": []string{}, "sync_errors": []agentauth.MachineSync{}}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			return result, vault.Disconnect(ctx, tx, owner, provider)
		}
		plan.after = func(ctx context.Context) (any, error) {
			rows, err := s.syncAgent(ctx, org, owner, provider, "", false)
			if err != nil {
				return nil, err
			}
			cleaned := []string{}
			failed := []agentauth.MachineSync{}
			for _, row := range rows {
				if row.Error == "" {
					cleaned = append(cleaned, row.MachineID)
				} else {
					failed = append(failed, row)
				}
			}
			result["cleaned_machines"] = cleaned
			result["sync_errors"] = failed
			return result, nil
		}
	default:
		return plan, 0, registry.ErrInvalid
	}
	return plan, 0, nil
}

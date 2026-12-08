package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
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
		targets, err := s.agentTargets(r.Context(), p.OrganizationID, p.ID, []string{id})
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
		{"POST " + accounts + "/{provider}/start", "start"},
		{"POST " + accounts + "/{provider}/complete", "complete"},
		{"POST " + accounts + "/{provider}/poll", "poll"},
		{"PATCH " + accounts + "/{provider}", "patch"},
		{"POST " + accounts + "/{provider}/sync", "sync"},
		{"DELETE " + accounts + "/{provider}", "delete"},
		{"PATCH " + accounts + "/{provider}/{account}", "patch-account"},
		{"POST " + accounts + "/{provider}/{account}/sync", "sync-account"},
		{"DELETE " + accounts + "/{provider}/{account}", "delete-account"},
		{"POST " + machine + "/sync", "machine-sync"},
		{"PUT " + machine + "/{provider}", "machine-assign"},
	} {
		s.agentAccountRoute(route.pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			return s.agentMutation(w, r, p, route.action)
		})
	}
}

type agentRequest struct {
	agentauth.CompleteInput
	MachineID        string   `json:"machine_id,omitempty"`
	MachineIDs       []string `json:"machine_ids,omitempty"`
	AllMachines      bool     `json:"all_machines,omitempty"`
	Assign           *bool    `json:"assign,omitempty"`
	Provider         string   `json:"provider,omitempty"`
	DefaultAccountID string   `json:"default_account_id,omitempty"`
	IsDefault        *bool    `json:"is_default,omitempty"`
	LabelPtr         *string  `json:"label_ptr,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	Sync             *bool    `json:"sync,omitempty"`
}

func decodeAgentRequest(r *http.Request, action string) (in agentRequest, err error) {
	switch action {
	case "complete":
		err = decode(r, &in.CompleteInput)
	case "start":
		var body struct {
			Method    string `json:"method"`
			Label     string `json:"label,omitempty"`
			AccountID string `json:"account_id,omitempty"`
		}
		err = decode(r, &body)
		in.Method, in.Label, in.AccountID = body.Method, body.Label, body.AccountID
	case "poll":
		var body struct {
			FlowID     string `json:"flow_id"`
			Label      string `json:"label,omitempty"`
			AccountID  string `json:"account_id,omitempty"`
			Auto       *bool  `json:"auto_sync,omitempty"`
			SetDefault *bool  `json:"set_default,omitempty"`
		}
		err = decode(r, &body)
		in.FlowID, in.Label, in.AccountID, in.AutoSync, in.SetDefault = body.FlowID, body.Label, body.AccountID, body.Auto, body.SetDefault
	case "patch":
		var body struct {
			Auto             *bool  `json:"auto_sync,omitempty"`
			DefaultAccountID string `json:"default_account_id,omitempty"`
		}
		err = decode(r, &body)
		in.AutoSync, in.DefaultAccountID = body.Auto, body.DefaultAccountID
	case "patch-account":
		var body struct {
			Label     *string `json:"label,omitempty"`
			IsDefault *bool   `json:"is_default,omitempty"`
		}
		err = decode(r, &body)
		in.LabelPtr, in.IsDefault = body.Label, body.IsDefault
	case "sync", "sync-account":
		var body struct {
			AccountID   string   `json:"account_id,omitempty"`
			MachineID   string   `json:"machine_id,omitempty"`
			MachineIDs  []string `json:"machine_ids,omitempty"`
			AllMachines bool     `json:"all_machines,omitempty"`
			Assign      *bool    `json:"assign,omitempty"`
		}
		err = decode(r, &body)
		in.AccountID, in.MachineID, in.MachineIDs, in.AllMachines, in.Assign = body.AccountID, body.MachineID, body.MachineIDs, body.AllMachines, body.Assign
	case "machine-sync":
		var body struct {
			Provider  string `json:"provider,omitempty"`
			AccountID string `json:"account_id,omitempty"`
		}
		err = decode(r, &body)
		in.Provider, in.AccountID = body.Provider, body.AccountID
	case "machine-assign":
		var body struct {
			Mode      string `json:"mode,omitempty"`
			AccountID string `json:"account_id,omitempty"`
			Sync      *bool  `json:"sync,omitempty"`
		}
		err = decode(r, &body)
		in.Mode, in.AccountID, in.Sync = body.Mode, body.AccountID, body.Sync
	case "delete", "delete-account":
		err = decode(r, &struct{}{})
	default:
		err = registry.ErrInvalid
	}
	return in, err
}

func collectTargetMachineIDs(single string, many []string) []string {
	out := []string{}
	seen := map[string]struct{}{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(single)
	for _, id := range many {
		add(id)
	}
	return out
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
	accountPathID := r.PathValue("account")
	if accountPathID != "" {
		in.AccountID = accountPathID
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
		label, err := agentauth.NormalizeLabel(in.Label)
		if err != nil {
			return plan, 0, err
		}
		if in.AccountID != "" {
			var exists bool
			if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?)`, in.AccountID, org, owner, provider).Scan(&exists); err != nil {
				return plan, 0, err
			}
			if !exists {
				return plan, 0, registry.ErrNotFound
			}
		}
		f, err := vault.OAuth.Start(ctx, provider, in.Method)
		if err != nil {
			return plan, 0, err
		}
		f.Label = label
		f.ReplaceAccountID = in.AccountID
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			return f.Start, vault.SaveFlow(ctx, tx, owner, f)
		}
	case "complete", "poll":
		var cred agentauth.Credential
		var err error
		method := in.Method
		saveLabel := in.Label
		saveAccountID := in.AccountID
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
			if saveLabel == "" {
				saveLabel = f.Label
			}
			if saveAccountID == "" {
				saveAccountID = f.ReplaceAccountID
			}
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
			if _, err := vault.SaveAccount(ctx, tx, owner, provider, method, cred, agentauth.SaveOptions{
				Label:      saveLabel,
				AccountID:  saveAccountID,
				AutoSync:   in.AutoSync,
				SetDefault: in.SetDefault,
			}); err != nil {
				return nil, err
			}
			return summary(ctx, tx)
		}
		plan.after = func(ctx context.Context) (any, error) {
			if _, err := s.syncAgent(ctx, org, owner, provider, nil, "", true); err != nil {
				return nil, err
			}
			return summary(ctx, s.DB.ReadDB())
		}
	case "patch":
		if in.AutoSync == nil && in.DefaultAccountID == "" {
			return plan, 0, registry.ErrInvalid
		}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := vault.UpdateProviderSettings(ctx, tx, owner, provider, in.AutoSync, in.DefaultAccountID); err != nil {
				return nil, err
			}
			return summary(ctx, tx)
		}
		if (in.AutoSync != nil && *in.AutoSync) || in.DefaultAccountID != "" {
			plan.after = func(ctx context.Context) (any, error) {
				if _, err := s.syncAgent(ctx, org, owner, provider, nil, "", true); err != nil {
					return nil, err
				}
				return summary(ctx, s.DB.ReadDB())
			}
		}
	case "patch-account":
		if in.LabelPtr == nil && in.IsDefault == nil {
			return plan, 0, registry.ErrInvalid
		}
		if in.IsDefault != nil && !*in.IsDefault && in.LabelPtr == nil {
			return plan, 0, registry.ErrInvalid
		}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := vault.UpdateAccount(ctx, tx, owner, provider, in.AccountID, in.LabelPtr, in.IsDefault); err != nil {
				return nil, err
			}
			return summary(ctx, tx)
		}
		if in.IsDefault != nil && *in.IsDefault {
			plan.after = func(ctx context.Context) (any, error) {
				if _, err := s.syncAgent(ctx, org, owner, provider, nil, "", true); err != nil {
					return nil, err
				}
				return summary(ctx, s.DB.ReadDB())
			}
		}
	case "sync", "sync-account":
		status, err := vault.Summary(ctx, s.DB.ReadDB(), owner, provider)
		if err != nil {
			return plan, 0, err
		}
		if !status.Connected {
			return plan, 0, registry.ErrConflict
		}
		if in.AccountID != "" {
			found := false
			for _, acct := range status.Accounts {
				if acct.AccountID == in.AccountID {
					found = true
					break
				}
			}
			if !found {
				return plan, 0, registry.ErrNotFound
			}
		}
		targetIDs := collectTargetMachineIDs(in.MachineID, in.MachineIDs)
		targets, err := s.agentTargets(ctx, org, owner, targetIDs)
		if err != nil {
			return plan, 0, err
		}
		shouldAssign := in.AccountID != "" && ((in.Assign != nil && *in.Assign) || (in.Assign == nil && (len(targetIDs) > 0 || in.AllMachines)))
		if shouldAssign {
			assignIDs := make([]string, 0, len(targets))
			for _, t := range targets {
				assignIDs = append(assignIDs, t.ID)
			}
			plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
				for _, mid := range assignIDs {
					if err := vault.SetMachineBinding(ctx, tx, owner, provider, mid, "account", in.AccountID); err != nil {
						return nil, err
					}
				}
				return map[string]any{"provider": provider, "account_id": in.AccountID, "results": []agentauth.MachineSync{}}, nil
			}
			plan.after = func(ctx context.Context) (any, error) {
				rows, err := s.syncAgent(ctx, org, owner, provider, assignIDs, "", false)
				if err != nil {
					return nil, err
				}
				return map[string]any{"provider": provider, "account_id": in.AccountID, "results": rows}, nil
			}
		} else {
			rows, err := s.syncAgent(ctx, org, owner, provider, targetIDs, in.AccountID, false)
			if err != nil {
				return plan, 0, err
			}
			res := map[string]any{"provider": provider, "results": rows}
			if in.AccountID != "" {
				res["account_id"] = in.AccountID
			}
			plan = agentValue(res)
		}
	case "machine-assign":
		mode := strings.TrimSpace(in.Mode)
		if mode == "" {
			if in.AccountID != "" {
				mode = "account"
			} else {
				mode = "default"
			}
		}
		if mode != "account" && mode != "default" && mode != "disabled" {
			return plan, 0, registry.ErrInvalid
		}
		if mode == "account" && in.AccountID == "" {
			return plan, 0, registry.ErrInvalid
		}
		targets, err := s.agentTargets(ctx, org, owner, []string{machine})
		if err != nil {
			return plan, 0, err
		}
		shouldSync := in.Sync == nil || *in.Sync
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := vault.SetMachineBinding(ctx, tx, owner, provider, machine, mode, in.AccountID); err != nil {
				return nil, err
			}
			items, err := s.agentMachineStatusesWithReader(ctx, tx, org, owner, targets[0])
			if err != nil {
				return nil, err
			}
			return map[string]any{"machine_id": machine, "items": items}, nil
		}
		if shouldSync && targets[0].Power == "running" {
			plan.after = func(ctx context.Context) (any, error) {
				rows, err := s.syncAgent(ctx, org, owner, provider, []string{machine}, "", false)
				if err != nil {
					return nil, err
				}
				items, err := s.agentMachineStatuses(ctx, org, owner, targets[0])
				if err != nil {
					return nil, err
				}
				return map[string]any{"machine_id": machine, "items": items, "results": rows}, nil
			}
		}
	case "machine-sync":
		if in.Provider != "" && !slices.Contains(agentauth.Providers, in.Provider) {
			return plan, 0, registry.ErrInvalid
		}
		if in.AccountID != "" && in.Provider == "" {
			return plan, 0, registry.ErrInvalid
		}
		targets, err := s.agentTargets(ctx, org, owner, []string{machine})
		if err != nil {
			return plan, 0, err
		}
		if in.AccountID != "" {
			plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
				if err := vault.SetMachineBinding(ctx, tx, owner, in.Provider, machine, "account", in.AccountID); err != nil {
					return nil, err
				}
				return map[string]any{"machine_id": machine}, nil
			}
			plan.after = func(ctx context.Context) (any, error) {
				if _, err := s.syncAgent(ctx, org, owner, in.Provider, []string{machine}, "", false); err != nil {
					return nil, err
				}
				items, err := s.agentMachineStatuses(ctx, org, owner, targets[0])
				if err != nil {
					return nil, err
				}
				return map[string]any{"machine_id": machine, "items": items}, nil
			}
		} else {
			for _, id := range agentauth.Providers {
				if in.Provider != "" && id != in.Provider {
					continue
				}
				resolved, err := vault.ResolveMachineAccount(ctx, s.DB.ReadDB(), owner, id, machine, slices.Contains(targets[0].SpecAgents, id))
				if err != nil {
					return plan, 0, err
				}
				if resolved.HasAccount || resolved.AssignmentMode == "disabled" {
					if _, err := s.syncAgent(ctx, org, owner, id, []string{machine}, "", false); err != nil {
						return plan, 0, err
					}
				}
			}
			items, err := s.agentMachineStatuses(ctx, org, owner, targets[0])
			if err != nil {
				return plan, 0, err
			}
			plan = agentValue(map[string]any{"machine_id": machine, "items": items})
		}
	case "delete":
		result := map[string]any{"provider": provider, "disconnected": true, "cleaned_machines": []string{}, "sync_errors": []agentauth.MachineSync{}}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			return result, vault.DisconnectProvider(ctx, tx, owner, provider)
		}
		plan.after = func(ctx context.Context) (any, error) {
			rows, err := s.syncAgent(ctx, org, owner, provider, nil, "", false)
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
	case "delete-account":
		result := map[string]any{"provider": provider, "account_id": in.AccountID, "disconnected": true, "cleaned_machines": []string{}, "sync_errors": []agentauth.MachineSync{}}
		plan.apply = func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := vault.DisconnectAccount(ctx, tx, owner, provider, in.AccountID); err != nil {
				return nil, err
			}
			return result, nil
		}
		plan.after = func(ctx context.Context) (any, error) {
			rows, err := s.syncAgent(ctx, org, owner, provider, nil, "", true)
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
			sum, err := vault.Summary(ctx, s.DB.ReadDB(), owner, provider)
			if err != nil {
				return nil, err
			}
			result["cleaned_machines"] = cleaned
			result["sync_errors"] = failed
			result["summary"] = sum
			return result, nil
		}
	default:
		return plan, 0, registry.ErrInvalid
	}
	return plan, 0, nil
}

package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const guestToolsPath = "/v1/guest/tools"

func guestToolAuthorization(machine, toolkit string) error {
	return &lifecycle.Failure{Code: "COMPOSIO_REAUTH_REQUIRED", Message: fmt.Sprintf(
		"Ask the machine owner to connect the app with %[1]s auth composio connect %[2]s, then run %[1]s auth composio bind %[3]s %[2]s CONNECTION.",
		brand.Command, toolkit, machine)}
}

func (s *Server) guestToolRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	handle := func(pattern string, fn func(http.ResponseWriter, *http.Request, auth.GuestPrincipal, string) error) {
		mux.HandleFunc(pattern, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestAutomation, peer.MachineID)
			if err != nil {
				return err
			}
			ctx, _, err := s.machineComposioScope(r.Context(), peer.MachineID)
			if err != nil {
				return err
			}
			return composioError(fn(w, r.WithContext(ctx), caller, secret))
		}))
	}
	handle("GET "+guestToolsPath+"/bindings", func(w http.ResponseWriter, r *http.Request, caller auth.GuestPrincipal, _ string) error {
		values, err := s.automation.accounts.ListMachineBindings(r.Context(), caller.OwnerID, peer.MachineID)
		if err != nil {
			return err
		}
		values = slices.DeleteFunc(values, func(value composio.MachineBinding) bool { return value.Status != "active" })
		toolkits := make([]string, 0, len(values))
		for _, value := range values {
			toolkits = append(toolkits, value.Toolkit)
		}
		return write(w, http.StatusOK, map[string]any{"toolkits": toolkits})
	})
	handle("GET "+guestToolsPath+"/catalogue", func(w http.ResponseWriter, r *http.Request, caller auth.GuestPrincipal, _ string) error {
		toolkit := r.URL.Query().Get("toolkit")
		connection, err := s.guestToolConnection(r, caller.OwnerID, peer.MachineID, toolkit, r.URL.Query().Get("connection"))
		if err != nil {
			return err
		}
		catalogue, err := s.automation.tools.Catalogue(r.Context(), caller.OwnerID, toolkit, connection.ID)
		if err != nil {
			return err
		}
		if r.URL.Query().Get("format") == "automation-typescript" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, err := fmt.Fprint(w, catalogue.MachineToolTypeScript())
			return err
		}
		return write(w, http.StatusOK, catalogue)
	})
	handle("POST "+guestToolsPath+"/{slug}/execute", func(w http.ResponseWriter, r *http.Request, caller auth.GuestPrincipal, secret string) error {
		var call composio.ToolCall
		if err := enrollmentJSON(w, r, &call, 1<<20); err != nil {
			return err
		}
		if call.SchemaHash == "" {
			return registry.ErrInvalid
		}
		connection, err := s.guestToolConnection(r, caller.OwnerID, peer.MachineID, call.Toolkit, call.Connection)
		if err != nil {
			return err
		}
		_, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestAutomation, peer.MachineID, 100*time.Second)
		if err != nil {
			return err
		}
		defer release()
		ctx, cancel := watchGuestAuthority(r.Context(), check)
		defer cancel(nil)
		intent := envelope(r, auth.Principal{ID: caller.ID}, call)
		call.Connection = ""
		scope := composio.MachineToolScope{OwnerID: caller.OwnerID, MachineID: peer.MachineID, Connection: connection, Check: check}
		result, err := s.automation.tools.ExecuteMachineTool(ctx, intent, scope, r.PathValue("slug"), call)
		if err != nil {
			return err
		}
		w.Header().Set("Location", guestToolsPath+"/executions/"+result.ID)
		return write(w, http.StatusOK, result)
	})
	handle("GET "+guestToolsPath+"/executions/{id}", func(w http.ResponseWriter, r *http.Request, caller auth.GuestPrincipal, _ string) error {
		result, err := s.automation.tools.Execution(r.Context(), caller.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, result)
	})
}

func (s *Server) guestToolConnection(r *http.Request, owner, machine, toolkit, name string) (composio.Connection, error) {
	if !automationToolkit.MatchString(toolkit) {
		return composio.Connection{}, registry.ErrInvalid
	}
	ctx, ownership, err := s.machineComposioScope(r.Context(), machine)
	if err != nil {
		return composio.Connection{}, err
	}
	if ownership.Visibility == registry.MachineShared {
		if name == "" {
			return composio.Connection{}, registry.ErrNotFound
		}
		return s.automation.accounts.ResolveConnection(ctx, owner, toolkit, name)
	}
	if name != "" {
		return composio.Connection{}, registry.ErrInvalid
	}
	connection, err := s.automation.accounts.ResolveMachineConnection(ctx, owner, machine, toolkit)
	if errors.Is(err, registry.ErrNotFound) || errors.Is(err, composio.ErrConnectionInactive) {
		err = guestToolAuthorization(machine, toolkit)
	}
	return connection, err
}

// Managed scripts import the same machine-scoped tools as the CLI. Their run
// proof already authenticates the caller and binds it to this execution.
func (s *Server) automationMachineTool(w http.ResponseWriter, r *http.Request, run automation.RunRecord, check func(context.Context) error) error {
	var input struct {
		Toolkit      string          `json:"toolkit"`
		Connection   string          `json:"connection,omitempty"`
		Slug         string          `json:"slug,omitempty"`
		SchemaHash   string          `json:"schema_hash,omitempty"`
		InvocationID string          `json:"invocation_id,omitempty"`
		Args         json.RawMessage `json:"args,omitempty"`
	}
	if err := enrollmentJSON(w, r, &input, 1<<20); err != nil {
		return err
	}
	ctx := r.Context()
	owner := run.PrincipalID
	if run.GuestGrantID != "" {
		var err error
		owner, err = s.Auth.GuestAutomationOwner(ctx, run.PrincipalID, run.GuestGrantID, run.MachineID)
		if err != nil {
			return err
		}
	}
	connection, err := s.guestToolConnection(r, owner, run.MachineID, input.Toolkit, input.Connection)
	if err != nil {
		return err
	}
	if r.PathValue("method") == "machine-toolkit" {
		catalogue, err := s.automation.tools.Catalogue(composio.WithOrganization(ctx, connection.OrganizationID, connection.Shared), owner, input.Toolkit, connection.ID)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]string{"source": catalogue.MachineToolTypeScript()})
	}
	if input.SchemaHash == "" {
		return registry.ErrInvalid
	}
	ctx, cancel := watchGuestAuthority(ctx, check)
	defer cancel(nil)
	call := composio.ToolCall{Toolkit: input.Toolkit, SchemaHash: input.SchemaHash, Arguments: input.Args}
	intent := registry.MutationRequest{PrincipalID: run.PrincipalID, Epoch: run.ControlEpoch, Key: input.InvocationID,
		Scope: "POST " + r.URL.EscapedPath() + "/" + input.Slug, Request: lifecycle.JSON(input)}
	scope := composio.MachineToolScope{OwnerID: owner, MachineID: run.MachineID, Connection: connection, Check: check}
	result, err := s.automation.tools.ExecuteMachineTool(ctx, intent, scope, input.Slug, call)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, result)
}

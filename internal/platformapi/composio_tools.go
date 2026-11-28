package platformapi

import (
	"net/http"
	"os"
	"strconv"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/registry"
)

// NewComposioToolService uses the operator's local concurrency limit.
func (s *Server) NewComposioToolService(service *composio.Service) *composio.ToolService {
	limit, _ := strconv.Atoi(os.Getenv("SANDBOX_COMPOSIO_TOOL_CONCURRENCY"))
	if limit < 1 || limit > 8 {
		limit = 8
	}
	return composio.NewToolService(s.DB, service, limit)
}

// RegisterComposioToolRoutes is called with the connection service shared by
// the management API and the automation runner.
func (s *Server) RegisterComposioToolRoutes(tools *composio.ToolService) {
	const base = "/v1/integrations/composio"
	s.composioRoute("GET "+base+"/catalogue", auth.ActionRead, func(w http.ResponseWriter, r *http.Request, actor auth.Principal) error {
		query := r.URL.Query()
		format := query.Get("format")
		if format != "" && format != "typescript" && format != "automation-typescript" {
			return registry.ErrInvalid
		}
		catalogue, err := tools.Catalogue(r.Context(), actor.ID, query.Get("toolkit"), query.Get("connection"))
		if err != nil {
			return err
		}
		w.Header().Set("ETag", `"`+catalogue.Hash+`"`)
		if r.Header.Get("If-None-Match") == w.Header().Get("ETag") {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		if format == "typescript" || format == "automation-typescript" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			var source string
			if format == "automation-typescript" {
				source = catalogue.AutomationTypeScript()
			} else {
				source = catalogue.TypeScript()
			}
			_, err := w.Write([]byte(source))
			return err
		}
		return write(w, http.StatusOK, catalogue)
	})
	s.composioRoute("POST "+base+"/tools/{slug}/execute", auth.ActionManage, func(w http.ResponseWriter, r *http.Request, actor auth.Principal) error {
		var call composio.ToolCall
		if err := decode(r, &call); err != nil {
			return registry.ErrInvalid
		}
		intent := envelope(r, actor, call)
		result, err := tools.Execute(r.Context(), intent, r.PathValue("slug"), call)
		if err != nil {
			return err
		}
		w.Header().Set("Location", base+"/executions/"+result.ID)
		return write(w, http.StatusOK, result)
	})
	s.composioRoute("GET "+base+"/executions/{id}", auth.ActionManage, func(w http.ResponseWriter, r *http.Request, actor auth.Principal) error {
		value, err := tools.Execution(r.Context(), actor.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.composioRoute("GET "+base+"/executions/{id}/provider-log", auth.ActionManage, func(w http.ResponseWriter, r *http.Request, actor auth.Principal) error {
		value, err := tools.ExecutionLog(r.Context(), actor.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
}

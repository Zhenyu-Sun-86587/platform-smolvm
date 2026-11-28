package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/automationdocs"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

func (s *Server) RegisterAutomationDescriptionRoutes() {
	s.AutomationDescription = s.acceptAutomationDescription
	s.CopyAutomationDescription = automationdocs.Copy
	s.route("GET /v1/automations/{job}/description", s.automationDescription)
	s.route("GET /v1/automation-descriptions", s.automationDescriptionSummaries)
	s.route("PUT /v1/automations/{job}/description/name", s.renameAutomationDescription)
}

func (s *Server) automationDocumentStore() automationdocs.Store {
	return automationdocs.Store{Read: s.DB.ReadDB(), Write: s.DB.DB()}
}

func (s *Server) automationDescription(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	job, err := s.automationJob(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	value, err := s.automationDocumentStore().ReadCurrent(r.Context(), job.ID, job.SourceHash)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, value)
}

func (s *Server) automationDescriptionSummaries(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	ids := r.URL.Query()["job"]
	if len(ids) > 24 {
		return registry.ErrInvalid
	}
	type summary struct {
		Name    string `json:"name,omitempty"`
		Summary string `json:"summary,omitempty"`
	}
	items := map[string]summary{}
	store := s.automationDocumentStore()
	for _, id := range ids {
		r.SetPathValue("job", id)
		job, err := s.automationJob(r, p, auth.ActionRead)
		if errors.Is(err, registry.ErrNotFound) || errors.Is(err, auth.ErrForbidden) {
			continue
		}
		if err != nil {
			return err
		}
		value, err := store.ReadCurrent(r.Context(), job.ID, job.SourceHash)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		next := summary{Name: value.Name}
		if value.Document != nil {
			next.Summary = value.Document.Summary
		}
		items[job.ID] = next
	}
	return write(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) renameAutomationDescription(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	job, err := s.automationJob(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	input.Name = strings.TrimSpace(input.Name)
	if len(input.Name) > 400 || utf8.RuneCountInString(input.Name) > 100 || strings.IndexFunc(input.Name, unicode.IsControl) != -1 {
		return registry.ErrInvalid
	}
	result, err := s.applyMutation(r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		var err error
		if input.Name == "" {
			_, err = tx.ExecContext(ctx, "DELETE FROM automation_display_names WHERE job_id=?", job.ID)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO automation_display_names (job_id,name) VALUES (?,?)
				ON CONFLICT(job_id) DO UPDATE SET name=excluded.name`, job.ID, input.Name)
		}
		return registry.MutationResult{MachineID: job.MachineID, Response: lifecycle.JSON(input)}, err
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, result)
}

var descriptionWorkers = make(chan struct{}, 2)
var descriptionQueue = make(chan struct{}, 12)

func (s *Server) acceptAutomationDescription(parent context.Context, machine, id string, generation int64, hash string, source automation.SourceBundle) {
	if !automationdocs.SourceHash.MatchString(hash) || hash != source.SourceHash || len(source.Files) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	job, err := automation.GetJob(ctx, s.DB.ReadDB(), id)
	if err != nil || job.MachineID != machine || job.Generation != generation || job.SourceHash != hash {
		return
	}
	files := make([]automationdocs.File, 0, min(len(source.Files), 32))
	for _, file := range source.Files[:min(len(source.Files), 32)] {
		files = append(files, automationdocs.File{Path: file.Path, Content: file.Content})
	}
	input := automationdocs.Prepare(source.Entry, files, source.Truncated || len(source.Files) > len(files))
	store := s.automationDocumentStore()
	claimed, err := store.Claim(ctx, id, hash, input.Truncated)
	if err != nil || !claimed {
		return
	}
	if os.Getenv("SANDBOX_AUTOMATION_DESCRIPTION_HARNESS") != "codex" {
		_ = store.Finish(ctx, id, hash, "The Codex Harness is not configured for automation descriptions.", nil)
		return
	}
	select {
	case descriptionQueue <- struct{}{}:
		go s.generateAutomationDescription(job, input)
	default:
		_ = store.Finish(ctx, id, hash, "The description generation queue was full.", nil)
	}
}

func (s *Server) generateAutomationDescription(job automation.JobRecord, input automationdocs.Input) {
	defer func() { <-descriptionQueue }()
	ctx, cancel := context.WithTimeout(context.Background(), 160*time.Second)
	defer cancel()
	store := s.automationDocumentStore()
	var document *automationdocs.Document
	reason := "Description generation could not start."
	defer func() {
		finish, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = store.Finish(finish, job.ID, job.SourceHash, reason, document)
	}()

	select {
	case descriptionWorkers <- struct{}{}:
		defer func() { <-descriptionWorkers }()
	case <-ctx.Done():
		reason = "Description generation timed out in the queue."
		return
	}
	current, err := automation.GetJob(ctx, s.DB.ReadDB(), job.ID)
	if err != nil || current.SourceHash != job.SourceHash {
		reason = "The job changed before the description could start."
		return
	}
	input.Previous, err = store.Previous(ctx, job.ID, job.SourceHash)
	if err != nil {
		return
	}
	prompt, err := json.Marshal(input)
	if err != nil || len(prompt) > 3*automationdocs.MaxInput {
		reason = "The bounded source could not be encoded for the Harness."
		return
	}

	principal := auth.Principal{ID: current.PrincipalID, CredentialID: current.CredentialID}
	var scope []byte
	err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT scope_json FROM credentials WHERE id=? AND principal_id=?", principal.CredentialID, principal.ID).Scan(&scope)
	if err != nil || json.Unmarshal(scope, &principal.Scope) != nil || principal.Authorize(auth.ActionManage, job.MachineID) != nil ||
		s.CheckAccessPrincipal(ctx, principal, job.MachineID) != nil {
		reason = "The job credential no longer authorizes description generation."
		return
	}
	binding, release, err := s.Access(ctx, principal, job.MachineID)
	if err != nil {
		reason = "The job's Guest was unavailable to the configured Harness."
		return
	}
	defer release()
	env, err := s.resolveEnvironment(ctx, binding, nil)
	if err != nil {
		reason = "The Harness environment could not be resolved."
		return
	}
	values := map[string]string{automationdocs.InputEnv: string(prompt)}
	for _, key := range []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value := env.Values[key]; value != "" {
			values[key] = value
		}
	}
	taskID, err := registry.NewID("task_")
	if err != nil {
		return
	}
	if s.accounts != nil {
		profile := filepath.Join(agents.StateDir, taskID, "codex")
		launch, err := s.accounts.ModelConfig(ctx, accounts.Choice{Kind: accounts.Model, Provider: "codex", MachineID: job.MachineID}, profile, values)
		if err != nil {
			reason = "The configured Codex account was unavailable."
			return
		}
		for key, value := range launch.Env {
			values[key] = value
		}
		if key := launch.RPCParams["apiKey"]; key != "" {
			values[agents.ModelKeyEnv] = key
		}
	}
	spec := tasks.Spec{Argv: []string{agents.CommandPath, "describe"}, Cwd: "/", Env: values,
		OutputLimit: 2 * automationdocs.MaxOutput, OutputPolicy: "cancel"}
	result, err := s.Call(ctx, binding, tasks.Request{Method: "start", TaskID: taskID, StartToken: taskID, Spec: &spec})
	if err != nil {
		reason = "The configured Codex Harness task could not be started."
		return
	}
	defer func() {
		if document == nil {
			cancel, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_, _ = s.Call(cancel, binding, tasks.Request{Method: "cancel", TaskID: taskID})
		}
	}()
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	for result.Task == nil || !result.Task.Terminal() {
		select {
		case <-ctx.Done():
			reason = "The configured Codex Harness timed out."
			return
		case <-tick.C:
		}
		result, err = s.Call(ctx, binding, tasks.Request{Method: "status", TaskID: taskID})
		if err != nil {
			reason = "The configured Codex Harness task result was unavailable."
			return
		}
	}
	if result.Task.State != "succeeded" {
		reason = "The configured Codex Harness did not return a completed description."
		return
	}
	result, err = s.Call(ctx, binding, tasks.Request{Method: "output", TaskID: taskID, Stream: "stdout", Limit: automationdocs.MaxOutput + 1})
	if err != nil || result.Output == nil || result.Output.Gap {
		reason = "The description output was unavailable or exceeded its limit."
		return
	}
	parsed, err := automationdocs.Parse(result.Output.Data, input.Previous)
	if err != nil {
		reason = "The configured Codex Harness returned an invalid description."
		return
	}
	document, reason = &parsed, ""
}

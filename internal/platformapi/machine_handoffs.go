package platformapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/handoff"
	"sandbox-platform/internal/registry"
)

const maxHandoffBaselineBytes = 32 << 20

var handoffRootLocks sync.Map

func lockHandoffRoot(machine, remotePath string) func() {
	key := machine + "\x00" + remotePath
	actual, _ := handoffRootLocks.LoadOrStore(key, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Server) machineHandoffRoutes() {
	s.routeMachineToken("GET /v1/machines/{machine}/handoffs", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionFiles, machine); err != nil {
			return err
		}
		if err := s.CheckAccessPrincipal(r.Context(), p, machine); err != nil {
			return err
		}
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 100 {
				limit = n
			}
		}
		items, err := s.DB.ListMachineHandoffs(r.Context(), machine, limit)
		if err != nil {
			return err
		}
		return write(w, 200, map[string]any{"machine_id": machine, "items": items})
	})

	s.routeMachineToken("POST /v1/machines/{machine}/handoff/plan", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionFiles, machine); err != nil {
			return err
		}
		var req struct {
			RemotePath string   `json:"remote_path"`
			LocalName  string   `json:"local_name"`
			IncludeGit *bool    `json:"include_git"`
			All        bool     `json:"all"`
			Excludes   []string `json:"excludes"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		includeGit := true
		if req.IncludeGit != nil {
			includeGit = *req.IncludeGit
		}
		if err := s.CheckAccessPrincipal(r.Context(), p, machine); err != nil {
			return err
		}
		binding, release, err := s.Access(r.Context(), p, machine)
		if err != nil {
			return err
		}
		defer release()
		session, err := s.openFileV2(r.Context(), binding, func(ctx context.Context) error {
			return s.CheckAccessPrincipal(ctx, p, machine)
		})
		if err != nil {
			return err
		}
		defer session.Close()

		caps, err := session.CapabilitiesV2()
		if err != nil {
			return err
		}
		wsHome := caps.WorkspaceHome
		if wsHome == "" {
			wsHome = systemdebian.WorkspaceHome
		}

		remotePath := strings.TrimSpace(req.RemotePath)
		if remotePath == "" {
			if req.LocalName != "" {
				if strings.ContainsAny(req.LocalName, "/\\\x00") || req.LocalName == "." || req.LocalName == ".." {
					return registry.ErrInvalid
				}
				remotePath = path.Join(wsHome, "workspace", req.LocalName)
			} else if last, ok, lerr := s.DB.LatestMachineHandoff(r.Context(), machine, ""); lerr == nil && ok {
				remotePath = last.RemotePath
			} else {
				return registry.ErrInvalid
			}
		} else {
			remotePath = resolveWorkspacePath(wsHome, remotePath)
		}
		if err := guestfiles.ValidateV2Path([]byte(remotePath), false); err != nil {
			return err
		}

		snap, err := session.HandoffScan([]byte(remotePath), includeGit, req.All, req.Excludes)
		if err != nil {
			return err
		}

		var ancestor *handoff.TreeSnapshot
		gzBytes, ok, err := s.DB.LatestMachineHandoffBaseline(r.Context(), machine, remotePath)
		if err != nil {
			return err
		}
		if ok {
			decoded, derr := gunzipSnapshot(gzBytes)
			if derr != nil {
				return derr
			}
			ancestor = &decoded
		}
		var last *registry.MachineHandoff
		if rec, ok, err := s.DB.LatestMachineHandoff(r.Context(), machine, remotePath); err != nil {
			return err
		} else if ok {
			last = &rec
		}
		return write(w, 200, map[string]any{
			"machine_id":      machine,
			"workspace_home":  wsHome,
			"remote_path":     remotePath,
			"remote_snapshot": snap,
			"ancestor":        ancestor,
			"last_handoff":    last,
		})
	})

	s.routeMachineToken("POST /v1/machines/{machine}/handoff/apply", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionFiles, machine); err != nil {
			return err
		}
		q := r.URL.Query()
		remotePath := strings.TrimSpace(q.Get("path"))
		if err := guestfiles.ValidateV2Path([]byte(remotePath), false); err != nil {
			return registry.ErrInvalid
		}
		owner := strings.TrimSpace(q.Get("owner"))
		if owner == "" {
			owner = systemdebian.WorkspaceUser
		}
		if owner != systemdebian.WorkspaceUser && owner != "root" {
			return registry.ErrInvalid
		}
		digest := strings.TrimSpace(r.Header.Get("X-Content-SHA256"))
		if !guestfiles.ValidV2SHA256(digest) {
			return registry.ErrInvalid
		}
		size := r.ContentLength
		if rawSize := strings.TrimSpace(r.Header.Get("X-File-Size")); rawSize != "" {
			n, err := strconv.ParseInt(rawSize, 10, 64)
			if err != nil || n <= 0 || (r.ContentLength >= 0 && n != r.ContentLength) {
				return registry.ErrInvalid
			}
			size = n
		}
		if size <= 0 || size > guestfiles.MaxV2Bytes {
			return registry.ErrInvalid
		}
		fileCount, _ := strconv.Atoi(q.Get("file_count"))

		if err := s.CheckAccessPrincipal(r.Context(), p, machine); err != nil {
			return err
		}
		unlock := lockHandoffRoot(machine, remotePath)
		defer unlock()
		binding, release, err := s.Access(r.Context(), p, machine)
		if err != nil {
			return err
		}
		defer release()
		session, err := s.openFileV2(r.Context(), binding, func(ctx context.Context) error {
			return s.CheckAccessPrincipal(ctx, p, machine)
		})
		if err != nil {
			return err
		}
		defer session.Close()

		receipt, err := session.HandoffApply([]byte(remotePath), size, digest, owner, r.Body, nil)
		if err != nil {
			return err
		}
		rec, err := s.DB.RecordMachineHandoff(r.Context(), registry.MachineHandoff{
			MachineID:     machine,
			Direction:     "handoff",
			RemotePath:    remotePath,
			LocalName:     q.Get("local_name"),
			StreamSHA256:  digest,
			FileCount:     fileCount,
			TransferBytes: size,
			GitHead:       q.Get("git_head"),
			CreatedBy:     p.ID,
		})
		if err != nil {
			return err
		}
		return write(w, 200, map[string]any{
			"handoff_id":  rec.ID,
			"machine_id":  machine,
			"remote_path": remotePath,
			"receipt":     receipt,
		})
	})

	s.routeMachineToken("PUT /v1/machines/{machine}/handoff/baseline", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionFiles, machine); err != nil {
			return err
		}
		if err := s.CheckAccessPrincipal(r.Context(), p, machine); err != nil {
			return err
		}
		q := r.URL.Query()
		remotePath := strings.TrimSpace(q.Get("path"))
		if err := guestfiles.ValidateV2Path([]byte(remotePath), false); err != nil {
			return registry.ErrInvalid
		}
		gzBody, err := io.ReadAll(io.LimitReader(r.Body, maxHandoffBaselineBytes+1))
		if err != nil {
			return err
		}
		if len(gzBody) == 0 || len(gzBody) > maxHandoffBaselineBytes {
			return registry.ErrInvalid
		}
		snap, err := gunzipSnapshot(gzBody)
		if err != nil || snap.Root != remotePath {
			return registry.ErrInvalid
		}
		unlock := lockHandoffRoot(machine, remotePath)
		defer unlock()
		direction := q.Get("direction")
		fileCount := len(snap.Entries)
		if direction == "handback" {
			transferBytes, _ := strconv.ParseInt(q.Get("transfer_bytes"), 10, 64)
			rec, err := s.DB.RecordMachineHandoff(r.Context(), registry.MachineHandoff{
				MachineID:     machine,
				Direction:     "handback",
				RemotePath:    remotePath,
				LocalName:     q.Get("local_name"),
				StreamSHA256:  q.Get("stream_sha256"),
				FileCount:     fileCount,
				TransferBytes: transferBytes,
				GitHead:       q.Get("git_head"),
				AncestorGZ:    gzBody,
				CreatedBy:     p.ID,
			})
			if err != nil {
				return err
			}
			return write(w, 200, map[string]any{"handoff_id": rec.ID, "saved": true, "entries": fileCount})
		}
		if err := s.DB.UpdateMachineHandoffBaseline(r.Context(), machine, remotePath, gzBody, fileCount); err != nil {
			return err
		}
		return write(w, 200, map[string]any{"saved": true, "entries": fileCount})
	})

	s.routeMachineToken("POST /v1/machines/{machine}/handback/fetch", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionFiles, machine); err != nil {
			return err
		}
		var req struct {
			RemotePath string              `json:"remote_path"`
			Blobs      []handoff.FetchBlob `json:"blobs"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if err := guestfiles.ValidateV2Path([]byte(req.RemotePath), false); err != nil {
			return registry.ErrInvalid
		}
		if err := s.CheckAccessPrincipal(r.Context(), p, machine); err != nil {
			return err
		}
		binding, release, err := s.Access(r.Context(), p, machine)
		if err != nil {
			return err
		}
		defer release()
		session, err := s.openFileV2(r.Context(), binding, func(ctx context.Context) error {
			return s.CheckAccessPrincipal(ctx, p, machine)
		})
		if err != nil {
			return err
		}
		defer session.Close()

		raw := w.Header()
		raw.Set("Content-Type", "application/octet-stream")
		raw.Set("Content-Disposition", "attachment")
		raw.Set("Content-Security-Policy", "sandbox")
		raw.Add("Trailer", "X-Content-SHA256")
		body := &fileResponse{w: w}
		receipt, err := session.HandoffFetch([]byte(req.RemotePath), req.Blobs, body)
		if err != nil {
			if body.started {
				panic(http.ErrAbortHandler)
			}
			raw.Del("Content-Type")
			raw.Del("Content-Disposition")
			raw.Del("Trailer")
			return err
		}
		if !body.started {
			raw.Del("Trailer")
		}
		raw.Set("X-Content-SHA256", receipt.SHA256)
		return nil
	})
}

func resolveWorkspacePath(workspaceHome, value string) string {
	if strings.HasPrefix(value, "/") {
		return path.Clean(value)
	}
	if value == "~" {
		return path.Clean(workspaceHome)
	}
	if strings.HasPrefix(value, "~/") {
		return path.Join(workspaceHome, strings.TrimPrefix(value, "~/"))
	}
	return path.Join(workspaceHome, value)
}

func gunzipSnapshot(gzBytes []byte) (handoff.TreeSnapshot, error) {
	var snap handoff.TreeSnapshot
	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return snap, err
	}
	defer gz.Close()
	if err := json.NewDecoder(io.LimitReader(gz, 256<<20)).Decode(&snap); err != nil {
		return snap, err
	}
	if snap.Root == "" {
		return snap, errors.New("empty snapshot root")
	}
	return snap, nil
}

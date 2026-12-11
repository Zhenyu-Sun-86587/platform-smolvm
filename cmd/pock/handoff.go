package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/handoff"
)

const handbackFetchBatchSize = 500

type localHandoffBinding struct {
	Origin        string    `json:"origin,omitempty"`
	Profile       string    `json:"profile,omitempty"`
	MachineID     string    `json:"machine_id"`
	MachineName   string    `json:"machine_name,omitempty"`
	RemotePath    string    `json:"remote_path"`
	LastDirection string    `json:"last_direction,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type localHandoffState struct {
	Workspaces map[string]localHandoffBinding `json:"workspaces"`
}

type handoffPlanResponse struct {
	MachineID      string                `json:"machine_id"`
	WorkspaceHome  string                `json:"workspace_home"`
	RemotePath     string                `json:"remote_path"`
	RemoteSnapshot handoff.TreeSnapshot  `json:"remote_snapshot"`
	Ancestor       *handoff.TreeSnapshot `json:"ancestor"`
	LastHandoff    *handoff.Record       `json:"last_handoff"`
}

type handoffApplyResponse struct {
	HandoffID  string               `json:"handoff_id"`
	MachineID  string               `json:"machine_id"`
	RemotePath string               `json:"remote_path"`
	Receipt    handoff.ApplyReceipt `json:"receipt"`
}

func (c *client) handoffDir() (string, error) {
	base, err := c.localDirectory()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "handoff")
	if err := ensurePrivateDirectory(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (c *client) loadHandoffState() (localHandoffState, error) {
	dir, err := c.handoffDir()
	if err != nil {
		return localHandoffState{}, err
	}
	var st localHandoffState
	err = readPrivateJSON(filepath.Join(dir, "state.json"), 2<<20, &st)
	if errors.Is(err, os.ErrNotExist) {
		return localHandoffState{Workspaces: map[string]localHandoffBinding{}}, nil
	}
	if err != nil {
		return localHandoffState{}, err
	}
	if st.Workspaces == nil {
		st.Workspaces = map[string]localHandoffBinding{}
	}
	return st, nil
}

func (c *client) saveHandoffBinding(absLocal string, binding localHandoffBinding) error {
	dir, err := c.handoffDir()
	if err != nil {
		return err
	}
	st, err := c.loadHandoffState()
	if err != nil {
		st = localHandoffState{Workspaces: map[string]localHandoffBinding{}}
	}
	binding.Origin = c.origin
	binding.Profile = c.profileName
	binding.UpdatedAt = time.Now().UTC()
	st.Workspaces[absLocal] = binding
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(dir, "state.json"), append(raw, '\n'))
}

func (c *client) handoffStatCachePath(absLocal string) string {
	dir, err := c.handoffDir()
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(absLocal))
	return filepath.Join(dir, "cache-"+hex.EncodeToString(sum[:16])+".json")
}

func (c *client) handoffBaselinePath(absLocal, machineID, remotePath string) string {
	dir, err := c.handoffDir()
	if err != nil {
		return ""
	}
	scope := c.origin + "\x00" + c.profileName + "\x00" + absLocal + "\x00" + machineID + "\x00" + remotePath
	sum := sha256.Sum256([]byte(scope))
	return filepath.Join(dir, "base-"+hex.EncodeToString(sum[:16])+".json.gz")
}

func gzipSnapshotBytes(snap handoff.TreeSnapshot) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if err := json.NewEncoder(gz).Encode(snap); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readLocalBaseline(path string) (*handoff.TreeSnapshot, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("corrupt local handoff baseline %s: %w", path, err)
	}
	defer gz.Close()
	var snap handoff.TreeSnapshot
	if err := json.NewDecoder(gz).Decode(&snap); err != nil || snap.Root == "" {
		return nil, fmt.Errorf("invalid local handoff baseline %s", path)
	}
	return &snap, nil
}

func detectGitHead(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short=12", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (c *client) resolveHandoffTarget(ctx context.Context, args []string, absLocal string) (machine, localHandoffBinding, bool, error) {
	st, _ := c.loadHandoffState()
	saved, hasSaved := st.Workspaces[absLocal]
	var ref string
	if len(args) > 0 {
		ref = args[0]
	} else if hasSaved && saved.MachineID != "" {
		ref = saved.MachineID
	} else {
		return machine{}, localHandoffBinding{}, false, errors.New("specify a MACHINE (after the first handoff, this directory remembers its machine)")
	}
	m, err := c.machine(ctx, ref)
	if err != nil {
		return machine{}, localHandoffBinding{}, false, err
	}
	return m, saved, hasSaved && saved.MachineID == m.ID, nil
}

func (c *client) handoffPlan(ctx context.Context, machineID, remotePath, localName string, includeGit, all bool, excludes []string) (handoffPlanResponse, error) {
	body := map[string]any{
		"remote_path": remotePath,
		"local_name":  localName,
		"include_git": includeGit,
		"all":         all,
		"excludes":    excludes,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return handoffPlanResponse{}, err
	}
	resp, err := c.request(ctx, http.MethodPost, res("machines", machineID)+"/handoff/plan", bytes.NewReader(raw), http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return handoffPlanResponse{}, err
	}
	defer resp.Body.Close()
	var out handoffPlanResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return handoffPlanResponse{}, err
	}
	return out, nil
}

func (c *client) saveRemoteBaseline(ctx context.Context, absLocal, machineID, remotePath, direction, localName, gitHead, streamSHA string, transferBytes int64, snap handoff.TreeSnapshot) error {
	snap.Root = remotePath
	gzBytes, err := gzipSnapshotBytes(snap)
	if err != nil {
		return err
	}
	if localPath := c.handoffBaselinePath(absLocal, machineID, remotePath); localPath != "" {
		if err := writePrivate(localPath, gzBytes); err != nil {
			return err
		}
	}
	q := url.Values{
		"path":           {remotePath},
		"direction":      {direction},
		"local_name":     {localName},
		"git_head":       {gitHead},
		"stream_sha256":  {streamSHA},
		"transfer_bytes": {strconv.FormatInt(transferBytes, 10)},
	}
	resp, err := c.request(ctx, http.MethodPut, res("machines", machineID)+"/handoff/baseline?"+q.Encode(),
		bytes.NewReader(gzBytes), http.Header{"Content-Type": {"application/gzip"}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func printDiffEntries(w io.Writer, changes []handoff.DiffEntry, summary handoff.ReconcileSummary) {
	for _, ch := range changes {
		prefix := " "
		switch ch.Action {
		case "add":
			prefix = "+"
		case "modify", "chmod", "symlink":
			prefix = "~"
		case "delete":
			prefix = "-"
		case "copy_local":
			prefix = "="
		case "conflict":
			prefix = "!"
		}
		fmt.Fprintf(w, "  %s %s (%s)\n", prefix, ch.Path, ch.Action)
	}
	fmt.Fprintf(w, "Summary: +%d ~%d -%d copied=%d unchanged=%d chunks_reused=%d transfer=%s\n",
		summary.Added, summary.Modified, summary.Deleted, summary.CopiedLocal, summary.Unchanged,
		summary.ChunksReused, formatTransferBytes(summary.BytesToTransfer))
}

func formatTransferBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (c *client) handoffCommand() *cobra.Command {
	var srcDir, destPath, user string
	var excludes []string
	var all, noGit, clean, force, dryRun, diffOnly, pushEnv, connectAfter bool

	cmd := sub("handoff [MACHINE]", "Incrementally transfer a local workspace directory into a machine", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if user != defaultSSHUser && user != "root" {
			return errors.New("--user must be pock or root")
		}
		absLocal, err := filepath.Abs(srcDir)
		if err != nil {
			return err
		}
		info, err := os.Stat(absLocal)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a directory", absLocal)
		}
		localName := filepath.Base(absLocal)
		if localName == "" || localName == "." || localName == "/" {
			return errors.New("choose a named directory to handoff")
		}

		m, saved, sameMachine, err := c.resolveHandoffTarget(cmd.Context(), args, absLocal)
		if err != nil {
			return err
		}
		remoteTarget := destPath
		if remoteTarget == "" && sameMachine && saved.RemotePath != "" {
			remoteTarget = saved.RemotePath
		}

		// When --env is requested, hard-exclude .env from normal workspace sync so it is ONLY uploaded via 0600 env push.
		effectiveExcludes := append([]string(nil), excludes...)
		if pushEnv {
			effectiveExcludes = append(effectiveExcludes, "/.env")
		}

		includeGit := !noGit
		if !c.jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Scanning local workspace and planning incremental handoff to %s…\n", m.displayName(m.ID))
		}
		localSnap, err := handoff.ScanWorkspace(cmd.Context(), absLocal, handoff.ScanOptions{
			IncludeGit: includeGit,
			All:        all,
			Excludes:   effectiveExcludes,
			CachePath:  c.handoffStatCachePath(absLocal),
		})
		if err != nil {
			return err
		}
		planResp, err := c.handoffPlan(cmd.Context(), m.ID, remoteTarget, localName, includeGit, all, effectiveExcludes)
		if err != nil {
			return err
		}
		ancestor := planResp.Ancestor
		if ancestor == nil {
			ancestor, err = readLocalBaseline(c.handoffBaselinePath(absLocal, m.ID, planResp.RemotePath))
			if err != nil {
				return err
			}
		}

		reconciled := handoff.Reconcile(localSnap, planResp.RemoteSnapshot, ancestor, handoff.ReconcileOptions{
			DestRoot:      planResp.RemotePath,
			Owner:         user,
			CreateParents: true,
			Clean:         clean,
			Force:         force,
		})

		if len(reconciled.Conflicts) > 0 {
			if c.jsonOutput {
				_ = c.print(cmd, map[string]any{
					"status":      "conflict",
					"machine_id":  m.ID,
					"remote_path": planResp.RemotePath,
					"conflicts":   reconciled.Conflicts,
				})
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Handoff aborted due to %d conflict(s) on %s:%s:\n", len(reconciled.Conflicts), m.displayName(m.ID), planResp.RemotePath)
				for _, cf := range reconciled.Conflicts {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ! %s (%s)\n", cf.Path, cf.Reason)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "Re-run with --diff to inspect or --force to overwrite remote conflicts.")
			}
			return fmt.Errorf("%d handoff conflict(s) detected", len(reconciled.Conflicts))
		}

		if dryRun || diffOnly {
			if c.jsonOutput {
				return c.print(cmd, map[string]any{
					"dry_run":     true,
					"direction":   "handoff",
					"machine_id":  m.ID,
					"local_dir":   absLocal,
					"remote_path": planResp.RemotePath,
					"summary":     reconciled.Summary,
					"changes":     reconciled.Changes,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Handoff plan: %s -> %s:%s\n", absLocal, m.displayName(m.ID), planResp.RemotePath)
			printDiffEntries(cmd.OutOrStdout(), reconciled.Changes, reconciled.Summary)
			return nil
		}

		gitHead := detectGitHead(cmd.Context(), absLocal)
		if len(reconciled.Plan.Ops) == 0 && !reconciled.NeedsRootCreate {
			if err := c.saveHandoffBinding(absLocal, localHandoffBinding{
				MachineID:     m.ID,
				MachineName:   m.Name,
				RemotePath:    planResp.RemotePath,
				LastDirection: "handoff",
			}); err != nil {
				return err
			}
			// Only save baseline if none existed yet (do not churn converged baseline on no-op).
			if planResp.Ancestor == nil {
				if err := c.saveRemoteBaseline(cmd.Context(), absLocal, m.ID, planResp.RemotePath, "handoff", localName, gitHead, "", 0, reconciled.NextBase); err != nil {
					return fmt.Errorf("save handoff baseline: %w", err)
				}
			}
			if c.jsonOutput {
				return c.print(cmd, map[string]any{
					"direction":   "handoff",
					"machine_id":  m.ID,
					"local_dir":   absLocal,
					"remote_path": planResp.RemotePath,
					"up_to_date":  true,
					"summary":     reconciled.Summary,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Already up to date: %s:%s (%d unchanged)\n", m.displayName(m.ID), planResp.RemotePath, reconciled.Summary.Unchanged)
		} else {
			// Encode delta stream into an ephemeral system temp file (never inside project dir) and remove on exit.
			tmp, err := os.CreateTemp("", "pock-handoff-stream-*")
			if err != nil {
				return err
			}
			tmpPath := tmp.Name()
			defer os.Remove(tmpPath)

			streamBytes, streamSHA, err := handoff.EncodeApplyStream(reconciled.Plan, absLocal, reconciled.NeedBlobs, tmp)
			if err != nil {
				tmp.Close()
				return err
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				tmp.Close()
				return err
			}
			if !c.jsonOutput {
				fmt.Fprintf(cmd.ErrOrStderr(), "Uploading incremental delta (%s compressed, +%d ~%d -%d, %d FastCDC chunks reused) to %s:%s…\n",
					formatTransferBytes(streamBytes), reconciled.Summary.Added, reconciled.Summary.Modified,
					reconciled.Summary.Deleted, reconciled.Summary.ChunksReused, m.displayName(m.ID), planResp.RemotePath)
			}

			q := url.Values{
				"path":       {planResp.RemotePath},
				"owner":      {user},
				"local_name": {localName},
				"git_head":   {gitHead},
				"file_count": {strconv.Itoa(len(reconciled.NextBase.Entries))},
			}
			headers := http.Header{
				"Content-Type":     {"application/octet-stream"},
				"Content-Length":   {strconv.FormatUint(streamBytes, 10)},
				"X-File-Size":      {strconv.FormatUint(streamBytes, 10)},
				"X-Content-SHA256": {streamSHA},
			}
			resp, err := c.request(cmd.Context(), http.MethodPost, res("machines", m.ID)+"/handoff/apply?"+q.Encode(), tmp, headers)
			tmp.Close()
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			var applied handoffApplyResponse
			if err := json.NewDecoder(resp.Body).Decode(&applied); err != nil {
				return err
			}

			if err := c.saveRemoteBaseline(cmd.Context(), absLocal, m.ID, planResp.RemotePath, "handoff", localName, gitHead, streamSHA, int64(streamBytes), reconciled.NextBase); err != nil {
				return fmt.Errorf("handoff applied, but saving baseline failed: %w", err)
			}
			if err := c.saveHandoffBinding(absLocal, localHandoffBinding{
				MachineID:     m.ID,
				MachineName:   m.Name,
				RemotePath:    planResp.RemotePath,
				LastDirection: "handoff",
			}); err != nil {
				return err
			}

			if c.jsonOutput {
				if err := c.print(cmd, map[string]any{
					"handoff_id":   applied.HandoffID,
					"direction":    "handoff",
					"machine_id":   m.ID,
					"local_dir":    absLocal,
					"remote_path":  planResp.RemotePath,
					"stream_bytes": streamBytes,
					"summary":      reconciled.Summary,
					"receipt":      applied.Receipt,
				}); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Handed off %s -> %s:%s (%s sent, +%d ~%d -%d, copied=%d, chunks_reused=%d)\n",
					absLocal, m.displayName(m.ID), planResp.RemotePath, formatTransferBytes(streamBytes),
					reconciled.Summary.Added, reconciled.Summary.Modified, reconciled.Summary.Deleted,
					reconciled.Summary.CopiedLocal, reconciled.Summary.ChunksReused)
			}
		}

		if pushEnv {
			envFile := filepath.Join(absLocal, ".env")
			if _, err := os.Stat(envFile); err != nil {
				return fmt.Errorf("--env requested but %s was not found: %w", envFile, err)
			}
			envCmd := c.envPush()
			envCmd.SetOut(cmd.OutOrStdout())
			envCmd.SetErr(cmd.ErrOrStderr())
			envCmd.SetArgs([]string{m.ID, "--file", envFile, "--dest", planResp.RemotePath + "/.env", "--user", user})
			if err := envCmd.ExecuteContext(cmd.Context()); err != nil {
				return err
			}
		}

		if connectAfter {
			shellCmd := fmt.Sprintf("cd %s && exec ${SHELL:-/bin/bash} -l", shellWord(planResp.RemotePath))
			return c.connect(cmd, []string{m.ID, "/bin/sh", "-c", shellCmd}, user)
		}
		return nil
	})

	cmd.Flags().StringVarP(&destPath, "dest", "d", "", "Remote workspace directory (default ~/workspace/<dir-name>)")
	cmd.Flags().StringVarP(&srcDir, "src", "s", ".", "Local directory to hand off")
	cmd.Flags().StringArrayVar(&excludes, "exclude", nil, "Additional glob pattern to exclude (repeatable)")
	cmd.Flags().BoolVar(&all, "all", false, "Disable .gitignore and default build-artifact exclusions")
	cmd.Flags().BoolVar(&noGit, "no-git", false, "Exclude the .git directory")
	cmd.Flags().BoolVar(&clean, "clean", false, "Delete remote files that do not exist locally")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite two-sided conflicts in favor of local files")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan and print changes without transferring files")
	cmd.Flags().BoolVar(&diffOnly, "diff", false, "Show planned file changes without transferring files")
	cmd.Flags().BoolVar(&pushEnv, "env", false, "Upload local .env separately with 0600 permissions")
	cmd.Flags().BoolVar(&connectAfter, "connect", false, "Open an interactive shell in the remote workspace after handoff")
	cmd.Flags().StringVar(&user, "user", defaultSSHUser, "Remote workspace owner (pock or root)")

	cmd.AddCommand(c.handoffStatusCommand(), c.handoffListCommand())
	return cmd
}

func (c *client) handbackCommand() *cobra.Command {
	var fromPath, destDir string
	var excludes []string
	var all, clean, force, dryRun, diffOnly bool

	cmd := sub("handback [MACHINE]", "Incrementally transfer workspace changes back from a machine to local", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		absLocal, err := filepath.Abs(destDir)
		if err != nil {
			return err
		}
		localName := filepath.Base(absLocal)
		if localName == "" || localName == "." || localName == "/" {
			return errors.New("choose a named destination directory for handback")
		}

		m, saved, sameMachine, err := c.resolveHandoffTarget(cmd.Context(), args, absLocal)
		if err != nil {
			return err
		}
		remoteTarget := fromPath
		if remoteTarget == "" && sameMachine && saved.RemotePath != "" {
			remoteTarget = saved.RemotePath
		}

		// Security invariant (P0): never pull Guest .git/ metadata (hooks/config) back into a local repository.
		const includeGit = false
		if !c.jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Scanning %s and planning incremental handback…\n", m.displayName(m.ID))
		}
		planResp, err := c.handoffPlan(cmd.Context(), m.ID, remoteTarget, localName, includeGit, all, excludes)
		if err != nil {
			return err
		}
		if !planResp.RemoteSnapshot.Exists {
			return fmt.Errorf("remote workspace %s:%s does not exist", m.displayName(m.ID), planResp.RemotePath)
		}
		localSnap, err := handoff.ScanWorkspace(cmd.Context(), absLocal, handoff.ScanOptions{
			IncludeGit: includeGit,
			All:        all,
			Excludes:   excludes,
			CachePath:  c.handoffStatCachePath(absLocal),
		})
		if err != nil {
			return err
		}
		ancestor := planResp.Ancestor
		if ancestor == nil {
			ancestor, err = readLocalBaseline(c.handoffBaselinePath(absLocal, m.ID, planResp.RemotePath))
			if err != nil {
				return err
			}
		}
		// Filter out .git entries from ancestor during handback so local .git is untouched.
		if ancestor != nil {
			filtered := *ancestor
			filtered.Entries = make([]handoff.TreeEntry, 0, len(ancestor.Entries))
			for _, e := range ancestor.Entries {
				if !handoff.IsGitMetadataPath(e.Path) {
					filtered.Entries = append(filtered.Entries, e)
				}
			}
			ancestor = &filtered
		}

		reconciled := handoff.Reconcile(planResp.RemoteSnapshot, localSnap, ancestor, handoff.ReconcileOptions{
			DestRoot: absLocal,
			Clean:    clean,
			Force:    force,
		})

		if len(reconciled.Conflicts) > 0 {
			if c.jsonOutput {
				_ = c.print(cmd, map[string]any{
					"status":      "conflict",
					"machine_id":  m.ID,
					"remote_path": planResp.RemotePath,
					"local_dir":   absLocal,
					"conflicts":   reconciled.Conflicts,
				})
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Handback aborted due to %d local conflict(s) in %s:\n", len(reconciled.Conflicts), absLocal)
				for _, cf := range reconciled.Conflicts {
					fmt.Fprintf(cmd.ErrOrStderr(), "  ! %s (%s)\n", cf.Path, cf.Reason)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "Re-run with --diff to inspect or --force to overwrite local conflicts.")
			}
			return fmt.Errorf("%d handback conflict(s) detected", len(reconciled.Conflicts))
		}

		if dryRun || diffOnly {
			if c.jsonOutput {
				return c.print(cmd, map[string]any{
					"dry_run":     true,
					"direction":   "handback",
					"machine_id":  m.ID,
					"remote_path": planResp.RemotePath,
					"local_dir":   absLocal,
					"summary":     reconciled.Summary,
					"changes":     reconciled.Changes,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Handback plan: %s:%s -> %s\n", m.displayName(m.ID), planResp.RemotePath, absLocal)
			printDiffEntries(cmd.OutOrStdout(), reconciled.Changes, reconciled.Summary)
			return nil
		}

		if len(reconciled.Plan.Ops) == 0 {
			_ = c.saveHandoffBinding(absLocal, localHandoffBinding{
				MachineID:     m.ID,
				MachineName:   m.Name,
				RemotePath:    planResp.RemotePath,
				LastDirection: "handback",
			})
			if c.jsonOutput {
				return c.print(cmd, map[string]any{
					"direction":   "handback",
					"machine_id":  m.ID,
					"remote_path": planResp.RemotePath,
					"local_dir":   absLocal,
					"up_to_date":  true,
					"summary":     reconciled.Summary,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Already up to date: %s (%d unchanged)\n", absLocal, reconciled.Summary.Unchanged)
			return nil
		}

		// Download and verify ALL HTTP batches (EOF + X-Content-SHA256 trailer) into ephemeral temp files
		// BEFORE publishing any change to the local workspace!
		var batchFiles []*os.File
		defer func() {
			for _, f := range batchFiles {
				name := f.Name()
				_ = f.Close()
				_ = os.Remove(name)
			}
		}()

		if len(reconciled.NeedBlobs) > 0 {
			if !c.jsonOutput {
				fmt.Fprintf(cmd.ErrOrStderr(), "Downloading incremental delta (%s uncompressed, %d FastCDC chunks reused) from %s:%s…\n",
					formatTransferBytes(reconciled.Summary.BytesToTransfer), reconciled.Summary.ChunksReused, m.displayName(m.ID), planResp.RemotePath)
			}
			for start := 0; start < len(reconciled.NeedBlobs); start += handbackFetchBatchSize {
				end := min(start+handbackFetchBatchSize, len(reconciled.NeedBlobs))
				batch := reconciled.NeedBlobs[start:end]
				reqBody, err := json.Marshal(map[string]any{
					"remote_path": planResp.RemotePath,
					"blobs":       batch,
				})
				if err != nil {
					return err
				}
				resp, err := c.request(cmd.Context(), http.MethodPost, res("machines", m.ID)+"/handback/fetch",
					bytes.NewReader(reqBody), http.Header{"Content-Type": {"application/json"}})
				if err != nil {
					return err
				}
				tmp, err := os.CreateTemp("", "pock-handback-batch-*")
				if err != nil {
					resp.Body.Close()
					return err
				}
				batchFiles = append(batchFiles, tmp)
				verifyErr := fileV2VerifyDownload(resp, func(source io.Reader) error {
					_, cerr := io.Copy(tmp, source)
					return cerr
				})
				resp.Body.Close()
				if verifyErr != nil {
					return verifyErr
				}
				if _, err := tmp.Seek(0, io.SeekStart); err != nil {
					return err
				}
			}
		}

		readers := make([]io.Reader, len(batchFiles))
		for i, f := range batchFiles {
			readers[i] = f
		}
		receipt, err := handoff.ApplyHandbackStreams(reconciled.Plan, absLocal, readers, handoff.ApplyHandbackOptions{
			AllowGitMetadata: false,
		})
		if err != nil {
			return err
		}

		gitHead := detectGitHead(cmd.Context(), absLocal)
		if err := c.saveRemoteBaseline(cmd.Context(), absLocal, m.ID, planResp.RemotePath, "handback", localName, gitHead, receipt.StreamSHA256, int64(receipt.BytesReceived), reconciled.NextBase); err != nil {
			return fmt.Errorf("handback applied, but saving baseline failed: %w", err)
		}
		if err := c.saveHandoffBinding(absLocal, localHandoffBinding{
			MachineID:     m.ID,
			MachineName:   m.Name,
			RemotePath:    planResp.RemotePath,
			LastDirection: "handback",
		}); err != nil {
			return err
		}

		if c.jsonOutput {
			return c.print(cmd, map[string]any{
				"direction":   "handback",
				"machine_id":  m.ID,
				"remote_path": planResp.RemotePath,
				"local_dir":   absLocal,
				"summary":     reconciled.Summary,
				"receipt":     receipt,
			})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Handed back %s:%s -> %s (+%d ~%d -%d, copied=%d, chunks_reused=%d)\n",
			m.displayName(m.ID), planResp.RemotePath, absLocal,
			reconciled.Summary.Added, reconciled.Summary.Modified, reconciled.Summary.Deleted,
			reconciled.Summary.CopiedLocal, reconciled.Summary.ChunksReused)
		return nil
	})

	cmd.Flags().StringVarP(&fromPath, "from", "f", "", "Remote workspace directory (default: last handoff path or ~/workspace/<dir-name>)")
	cmd.Flags().StringVarP(&destDir, "dest", "d", ".", "Local destination directory")
	cmd.Flags().StringArrayVar(&excludes, "exclude", nil, "Additional glob pattern to exclude (repeatable)")
	cmd.Flags().BoolVar(&all, "all", false, "Disable .gitignore and default build-artifact exclusions")
	cmd.Flags().BoolVar(&clean, "clean", false, "Delete local files that do not exist on remote")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite two-sided conflicts in favor of remote files")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan and print changes without modifying local files")
	cmd.Flags().BoolVar(&diffOnly, "diff", false, "Show planned file changes without modifying local files")
	return cmd
}

func (c *client) handoffStatusCommand() *cobra.Command {
	var dir string
	cmd := sub("status", "Show remembered handoff binding for the local directory", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		absLocal, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		st, err := c.loadHandoffState()
		if err != nil {
			return err
		}
		binding, ok := st.Workspaces[absLocal]
		if !ok {
			if c.jsonOutput {
				return c.print(cmd, map[string]any{"local_dir": absLocal, "bound": false})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "No handoff binding recorded for %s\n", absLocal)
			return nil
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]any{"local_dir": absLocal, "bound": true, "binding": binding})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Local:  %s\nRemote: %s:%s\nLast:   %s (%s)\n",
			absLocal, binding.MachineID, binding.RemotePath, binding.LastDirection, binding.UpdatedAt.Format(time.RFC3339))
		return nil
	})
	cmd.Flags().StringVar(&dir, "dir", ".", "Local directory to inspect")
	return cmd
}

func (c *client) handoffListCommand() *cobra.Command {
	var limit int
	cmd := sub("list MACHINE", "List recorded handoff and handback events for a machine", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		id, err := c.machineID(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.show(cmd, fmt.Sprintf("%s/handoffs?limit=%d", res("machines", id), limit))
	})
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum number of history records")
	return cmd
}

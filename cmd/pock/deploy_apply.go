//go:build linux && cgo

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"sandbox-platform/internal/deploy"
	"sandbox-platform/internal/deployobserve"
)

const deployRequestLimit = 16 << 20

type roleFile struct {
	Path   string      `json:"path"`
	Digest string      `json:"digest"`
	Size   int64       `json:"size"`
	Mode   os.FileMode `json:"mode"`
}

type roleRequest struct {
	Op             string            `json:"op"`
	Target         deploy.Target     `json:"target"`
	Plan           deploy.TargetPlan `json:"plan"`
	PlanDigest     string            `json:"plan_digest"`
	Revision       string            `json:"revision"`
	Release        string            `json:"release"`
	ReleaseDigest  string            `json:"release_digest"`
	BundleManifest string            `json:"bundle_manifest,omitempty"`
	Files          []roleFile        `json:"files,omitempty"`
	Artifacts      map[string]string `json:"artifacts,omitempty"`
	LeaseOwner     bool              `json:"lease_owner,omitempty"`
	Resume         bool              `json:"resume,omitempty"`
	Upload         bool              `json:"upload,omitempty"`
}

type roleReply struct {
	Phase       string                    `json:"phase"`
	Observation deployobserve.Observation `json:"observation"`
	Staged      bool                      `json:"staged,omitempty"`
	Journal     bool                      `json:"journal,omitempty"`
}

type deployApplyResult struct {
	PlanDigest string         `json:"plan_digest"`
	Revision   string         `json:"revision"`
	Targets    []deployResult `json:"targets"`
}

type deployResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func registerDeployApply(root *cobra.Command, configPath, observationsPath, localTarget *string) {
	var planPath, expected string
	var resume bool
	apply := &cobra.Command{
		Use: "apply", Short: "Apply a reviewed release plan to the declared roles", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if *configPath == "" || planPath == "" || expected == "" {
				return deployInputError(errors.New("--config, --plan and --plan-digest are required"))
			}
			if *observationsPath != "" || *localTarget != "" || cmd.Flags().Changed("target") || cmd.Flags().Changed("role") {
				return deployInputError(errors.New("apply uses the targets in the reviewed plan and observes them over SSH"))
			}
			config, err := deploy.Load(*configPath)
			if err != nil {
				return deployInputError(err)
			}
			plan, err := readApplyPlan(planPath)
			if err != nil {
				return deployInputError(err)
			}
			if plan.Digest != expected {
				return deployInputError(errors.New("reviewed plan does not match --plan-digest"))
			}
			result, err := applyDeployment(cmd.Context(), config, plan, resume)
			if err != nil {
				return deployError(err)
			}
			out := json.NewEncoder(cmd.OutOrStdout())
			if compact, _ := cmd.Flags().GetBool("json"); !compact {
				out.SetIndent("", "  ")
			}
			return out.Encode(result)
		},
	}
	apply.Flags().StringVar(&planPath, "plan", "", "Reviewed deployment plan JSON file")
	apply.Flags().StringVar(&expected, "plan-digest", "", "Exact reviewed plan SHA-256")
	apply.Flags().BoolVar(&resume, "resume", false, "Continue an interrupted transaction for the same plan")
	root.AddCommand(apply, deployTargetCommand(), deployProxyCommand(), deployPrepareWorkerCommand())
}

func readApplyPlan(path string) (deploy.Plan, error) {
	f, err := os.Open(path)
	if err != nil {
		return deploy.Plan{}, err
	}
	defer f.Close()
	return decodeDeployJSON[deploy.Plan](io.LimitReader(f, deployRequestLimit+1))
}

func decodeDeployJSON[T any](r io.Reader) (T, error) {
	var result T
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		return result, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return result, errors.New("expected one deployment JSON object")
	}
	return result, nil
}

func writeRoleRequest(w io.Writer, req roleRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(raw) > deployRequestLimit {
		return errors.New("deployment request exceeds 16 MiB")
	}
	if err := binary.Write(w, binary.BigEndian, uint32(len(raw))); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func readRoleRequest(r io.Reader) (roleRequest, error) {
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return roleRequest{}, err
	}
	if size == 0 || size > deployRequestLimit {
		return roleRequest{}, errors.New("invalid deployment request length")
	}
	raw := make([]byte, int(size))
	if _, err := io.ReadFull(r, raw); err != nil {
		return roleRequest{}, err
	}
	return decodeDeployJSON[roleRequest](strings.NewReader(string(raw)))
}

func applyDeployment(ctx context.Context, cfg deploy.Config, plan deploy.Plan, resume bool) (deployApplyResult, error) {
	result := deployApplyResult{PlanDigest: plan.Digest, Revision: plan.InstallRevision}
	input := func(message string) (deployApplyResult, error) { return result, deploy.InputError{Message: message} }
	if err := deploy.ValidatePlanDigest(plan); err != nil {
		return input(err.Error())
	}
	if !plan.Executable || len(plan.Targets) == 0 || cfg.Release == nil {
		return input("apply requires an executable plan and an exact managed release pin")
	}
	if plan.Release == nil || *plan.Release != *cfg.Release {
		return input("reviewed plan does not match the configured release pin")
	}
	digest, err := deploy.ConfigDigest(cfg)
	if err != nil {
		return result, err
	}
	if digest != plan.ConfigDigest || cfg.InstallRevision != plan.InstallRevision || cfg.LockTarget != plan.ClusterLock.TargetID {
		return input("configuration or install revision changed since the plan was reviewed")
	}
	configured := make(map[string]deploy.Target, len(cfg.Targets))
	for _, t := range cfg.Targets {
		configured[t.ID] = t
	}
	ids := make([]string, 0, len(plan.Targets))
	for _, tp := range plan.Targets {
		t, ok := configured[tp.Desired.ID]
		if !ok || !reflect.DeepEqual(t, tp.Desired) || slices.Contains(ids, t.ID) {
			return input("reviewed plan targets do not match the deployment configuration")
		}
		ids = append(ids, t.ID)
	}

	manifest, err := deploy.VerifyRelease(cfg.Release.Path, cfg.Release.Digest)
	if err != nil {
		return result, fmt.Errorf("verify deployment release: %w", err)
	}
	release := filepath.Dir(cfg.Release.Path)
	bootstrap, err := newDeployBootstrap(release, manifest)
	if err != nil {
		return result, err
	}
	leaseTarget := configured[cfg.LockTarget]
	lease, err := bootstrap.open(ctx, leaseTarget, roleRequest{Op: "lease", Target: leaseTarget})
	if err != nil {
		return result, err
	}
	defer lease.close()
	var ready roleReply
	if err := json.NewDecoder(lease.out).Decode(&ready); err != nil {
		return result, lease.issue("acquire cluster installation lock", err)
	}
	if ready.Phase != "locked" {
		return result, errors.New("cluster installation lock was not acknowledged")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		_, _ = io.Copy(io.Discard, lease.out)
		cancel(errors.New("cluster installation lock SSH session ended"))
	}()

	// Check all selected roles before mutating any role. The lock target's
	// observation is shared with the read-only planner, including restrictions.
	requests := make(map[string]roleRequest, len(ids))
	replies := make(map[string]roleReply, len(ids)+1)
	for _, targetPlan := range plan.Targets {
		req, err := makeRoleRequest(release, cfg, manifest, plan, targetPlan, resume)
		if err != nil {
			return result, err
		}
		if err := bootstrap.call(ctx, req, &ready); err != nil {
			return result, err
		}
		requests[req.Target.ID], replies[req.Target.ID] = req, ready
	}
	if _, ok := replies[cfg.LockTarget]; !ok {
		if err := bootstrap.call(ctx, roleRequest{Op: "probe", Target: leaseTarget}, &ready); err != nil {
			return result, err
		}
		replies[cfg.LockTarget] = ready
	}
	observer := deploy.ObserverFunc(func(_ context.Context, _ deploy.Config, t deploy.Target) (deploy.Observation, error) {
		observation, err := deploymentObservation(replies[t.ID].Observation)
		if t.ID == cfg.LockTarget {
			observation.Lock = plan.ClusterLock.LockObservation
			// A fresh lock acquisition can create the reviewed, missing root.
			for _, tp := range plan.Targets {
				if tp.Desired.ID != t.ID {
					continue
				}
				for _, change := range tp.Changes {
					if change.Path == t.Paths.Root && change.Action == deploy.ActionCreate {
						for i := range observation.Paths {
							if observation.Paths[i].Path == t.Paths.Root {
								observation.Paths[i].State, observation.Paths[i].Detail = deploy.Missing, ""
							}
						}
					}
				}
			}
		}
		return observation, err
	})
	current, err := deploy.BuildPlan(ctx, cfg, deploy.Selection{TargetIDs: ids}, observer)
	if err != nil {
		return result, err
	}
	allNew := true
	for i, reviewed := range plan.Targets {
		t := reviewed.Desired
		reply := replies[t.ID]
		switch reply.Phase {
		case "complete":
			allNew = false
			if !targetPlanUnchanged(current.Targets[i]) || targetFindingsBlock(current, t.ID) {
				return result, fmt.Errorf("target %s drifted after applying this revision; make a new plan", t.ID)
			}
		case "", "new":
			if !reflect.DeepEqual(current.Targets[i], reviewed) || targetFindingsBlock(current, t.ID) {
				return result, fmt.Errorf("target %s changed since review; make a new plan", t.ID)
			}
		default:
			allNew = false
			if !resume {
				return result, fmt.Errorf("target %s has an interrupted transaction at %s; re-run the same plan with --resume", t.ID, reply.Phase)
			}
		}
	}

	if allNew && current.Digest != plan.Digest {
		return result, errors.New("live deployment evidence changed since review; make a new plan")
	}

	order := slices.Clone(ids)
	slices.SortStableFunc(order, func(a, b string) int {
		orderByRole := map[deploy.Role]int{deploy.Worker: 0, deploy.Control: 1, deploy.Proxy: 2}
		return orderByRole[configured[a].Role] - orderByRole[configured[b].Role]
	})
	for _, id := range order {
		if err := context.Cause(ctx); err != nil {
			return result, err
		}
		req, state := requests[id], replies[id]
		if state.Phase == "complete" && !state.Journal || targetPlanUnchanged(req.Plan) {
			result.Targets = append(result.Targets, deployResult{ID: id, Status: "unchanged"})
			continue
		}
		req.Op, req.Upload = "apply", state.Phase != "complete" && !state.Staged
		if err := bootstrap.call(ctx, req, &ready); err != nil {
			return result, err
		}
		if ready.Phase == "complete" {
			ready.Phase = "unchanged"
		}
		result.Targets = append(result.Targets, deployResult{ID: id, Status: ready.Phase})
	}
	return result, nil
}

func targetPlanUnchanged(p deploy.TargetPlan) bool {
	return p.InstallAction == deploy.ActionUnchanged && p.Restart == "none" &&
		!slices.ContainsFunc(p.Changes, func(c deploy.Change) bool { return c.Action != deploy.ActionUnchanged })
}

func targetFindingsBlock(plan deploy.Plan, id string) bool {
	return slices.ContainsFunc(plan.Findings, func(f deploy.Finding) bool {
		return (f.TargetID == id || f.TargetID == "") && (f.Severity == deploy.SeverityBlocker || f.Severity == deploy.SeverityUnknown)
	})
}

func makeRoleRequest(root string, cfg deploy.Config, manifest deploy.ReleaseManifest, plan deploy.Plan, tp deploy.TargetPlan, resume bool) (roleRequest, error) {
	t := tp.Desired
	req := roleRequest{Op: "probe", Target: t, Plan: tp, PlanDigest: plan.Digest, Revision: cfg.InstallRevision,
		Release: manifest.Version, ReleaseDigest: cfg.Release.Digest, LeaseOwner: t.ID == cfg.LockTarget, Resume: resume,
		Artifacts: make(map[string]string)}
	if t.Bundle != nil {
		req.BundleManifest = manifest.RuntimeBundle.Manifest
	}
	for _, artifact := range t.Artifacts {
		source, ok := manifest.ArtifactPath(t, artifact)
		if !ok {
			return req, fmt.Errorf("release does not supply artifact %s for %s", artifact.ID, t.ID)
		}
		req.Artifacts[artifact.Path] = source
	}
	paths := append(slices.Clone(manifest.Roles[t.Role]), filepath.Base(cfg.Release.Path))
	for _, member := range paths {
		want := strings.TrimPrefix(cfg.Release.Digest, "sha256:")
		if member != filepath.Base(cfg.Release.Path) {
			i := slices.IndexFunc(manifest.Files, func(f deploy.ReleaseFile) bool { return f.Path == member })
			if i < 0 {
				return req, fmt.Errorf("role file %s is not in the release index", member)
			}
			want = manifest.Files[i].SHA256
		}
		info, err := os.Stat(filepath.Join(root, member))
		if err != nil {
			return req, err
		}
		mode := os.FileMode(0o444)
		if info.Mode()&0o111 != 0 {
			mode = 0o555
		}
		req.Files = append(req.Files, roleFile{Path: member, Digest: want, Size: info.Size(), Mode: mode})
	}
	return req, nil
}

func deployTargetCommand() *cobra.Command {
	return &cobra.Command{Use: "target-session", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			input := bufio.NewReader(cmd.InOrStdin())
			req, err := readRoleRequest(input)
			if err != nil {
				return err
			}
			// The SSH bootstrap protects the temporary helper with a private
			// umask. Published release directories must be traversable by
			// the role account. Private files and staging use explicit modes.
			unix.Umask(0o022)
			return runRoleRequest(cmd.Context(), input, cmd.OutOrStdout(), req)
		},
	}
}

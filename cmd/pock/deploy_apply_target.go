//go:build linux && cgo

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"sandbox-platform/internal/deploy"
	"sandbox-platform/internal/deployobserve"
)

const roleJournal = ".deploy-transaction.json"

type roleTransaction struct {
	PlanDigest    string `json:"plan_digest"`
	Revision      string `json:"revision"`
	ReleaseDigest string `json:"release_digest"`
	Phase         string `json:"phase"`
}

type installMarker struct {
	Revision      string `json:"revision"`
	Release       string `json:"release"`
	ConfigDigest  string `json:"config_digest"`
	BundleDigest  string `json:"bundle_digest,omitempty"`
	StateReaderID string `json:"state_reader_id,omitempty"`
	ReleaseDigest string `json:"release_digest"`
}

func observeManagedRole(ctx context.Context, t deploy.Target) (deployobserve.Observation, error) {
	target := deploymentObservationTarget(t)
	target.CatalogWAL = true
	return deployobserve.Observe(ctx, target)
}

func runRoleRequest(ctx context.Context, in io.Reader, out io.Writer, req roleRequest) error {
	if os.Geteuid() != 0 {
		return errors.New("managed roles require a privileged SSH session")
	}
	encode := json.NewEncoder(out)
	if req.Op == "lease" {
		lock, err := acquireRoleLock(req.Target.Paths.Lock)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := encode.Encode(roleReply{Phase: "locked"}); err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, in)
		return err
	}
	if req.Op != "probe" && req.Op != "apply" {
		return errors.New("invalid managed deployment request")
	}
	t := req.Target
	if req.Op == "apply" {
		lockPath := t.Paths.Lock
		if req.LeaseOwner {
			lockPath = filepath.Join(t.Paths.Root, ".deploy-target.lock")
		}
		lock, err := acquireRoleLock(lockPath)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	observed, err := observeManagedRole(ctx, t)
	if err != nil {
		return err
	}
	reply := roleReply{Phase: "new", Observation: observed}
	if req.Revision == "" && req.Op == "probe" {
		return encode.Encode(reply)
	}
	if err := checkRoleRequest(req); err != nil {
		return err
	}
	if observedConfigDigest(observed, t.Paths.Config) != t.ConfigDigest {
		return errors.New("on-target role configuration is absent or no longer matches the reviewed SHA-256")
	}
	journalPath := filepath.Join(t.Paths.Root, roleJournal)
	tx, err := readDeployState[roleTransaction](journalPath)
	if err != nil {
		return err
	}
	if observed.Install.Revision == req.Revision {
		marker, err := readDeployState[installMarker](t.Paths.InstallState)
		if err != nil {
			return err
		}
		if marker != desiredMarker(req) {
			return errors.New("installed revision was reused with a different release or config")
		}
		selected, err := os.Readlink(filepath.Join(t.Paths.Root, "current"))
		if err != nil || selected != filepath.Join("releases", req.Revision) {
			return errors.New("installed revision does not match the selected release")
		}
		if err := verifyRoleStage(releaseDir(req), req.Files); err != nil {
			return err
		}
		if tx.Phase != "" && (tx.PlanDigest != req.PlanDigest || tx.Revision != req.Revision || tx.ReleaseDigest != req.ReleaseDigest) {
			return errors.New("an unrelated deployment transaction is pending")
		}
		reply.Phase, reply.Journal = "complete", tx.Phase != ""
		if req.Op == "apply" && tx.Phase != "" {
			if err := removeRoleJournal(journalPath); err != nil {
				return err
			}
		}
		return encode.Encode(reply)
	}
	if tx.Phase != "" {
		if tx.PlanDigest != req.PlanDigest || tx.Revision != req.Revision || tx.ReleaseDigest != req.ReleaseDigest {
			return errors.New("an unrelated deployment transaction is pending")
		}
		reply.Phase = tx.Phase
	} else if observed.Install.Revision != req.Plan.ObservedRevision ||
		(observed.Install.State != deployobserve.Missing && observed.Install.State != deployobserve.Present) {
		return errors.New("installed revision no longer matches the reviewed plan")
	}
	if _, err := os.Lstat(releaseDir(req)); err == nil {
		if err := verifyRoleStage(releaseDir(req), req.Files); err != nil {
			return err
		}
		reply.Staged = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if req.Op == "probe" {
		if err := checkRoleConfig(req); err != nil {
			return err
		}
		return encode.Encode(reply)
	}
	if tx.Phase != "" && !req.Resume {
		return errors.New("interrupted installation requires --resume")
	}
	if tx.Phase != "" {
		if err := checkRoleConfig(req); err != nil {
			return err
		}
		for _, capability := range observed.Capabilities {
			if capability.State != deployobserve.Present {
				return fmt.Errorf("target capability %s changed during this transaction: %s", capability.ID, capability.Detail)
			}
		}
	}
	if tx.Phase == "" {
		if err := recheckRoleMutation(req, observed); err != nil {
			return err
		}
		tx = roleTransaction{PlanDigest: req.PlanDigest, Revision: req.Revision, ReleaseDigest: req.ReleaseDigest, Phase: "receiving"}
		if err := writeRoleJSON(journalPath, tx, 0o600); err != nil {
			return err
		}
	}
	if req.Upload {
		if err := receiveRoleStage(in, req); err != nil {
			return err
		}
	} else if !reply.Staged {
		return errors.New("release stage was not supplied")
	}
	if err := advanceRole(ctx, req, tx, journalPath); err != nil {
		return fmt.Errorf("installation %s interrupted: %w", req.Revision, err)
	}
	return encode.Encode(roleReply{Phase: "applied"})
}

func acquireRoleLock(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errors.New("invalid managed lock path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("managed lock must be a regular file")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another managed release operation holds %s: %w", path, err)
	}
	return f, nil
}

func observedConfigDigest(o deployobserve.Observation, path string) string {
	for _, p := range o.Paths {
		if p.Path == path && p.State == deployobserve.Present {
			return p.Digest
		}
	}
	return ""
}

func desiredMarker(req roleRequest) installMarker {
	m := installMarker{Revision: req.Revision, Release: req.Release, ConfigDigest: req.Target.ConfigDigest, ReleaseDigest: req.ReleaseDigest}
	if req.Target.Bundle != nil {
		m.BundleDigest, m.StateReaderID = req.Target.Bundle.Digest, req.Target.Bundle.ReaderID
	}
	return m
}

func checkRoleRequest(req roleRequest) error {
	if !filepath.IsLocal(req.Revision) || filepath.Base(req.Revision) != req.Revision || req.Revision == "." ||
		!deploymentDigest(req.PlanDigest) || !deploymentDigest(req.ReleaseDigest) || len(req.Files) == 0 ||
		req.Target.ID != req.Plan.Desired.ID {
		return errors.New("invalid reviewed role request")
	}
	if req.Target.Role == deploy.Worker && req.Target.Paths.WorkerDB != filepath.Join(req.Target.Paths.Data, "worker", "catalog.sqlite") {
		return errors.New("Worker database must be paths.data/worker/catalog.sqlite for the managed Worker unit")
	}
	checked := make(map[string]bool, len(req.Files))
	for _, f := range req.Files {
		if !filepath.IsLocal(f.Path) || filepath.Clean(f.Path) != f.Path || f.Path == "." || f.Size < 0 ||
			!deploymentDigest("sha256:"+f.Digest) || (f.Mode != 0o444 && f.Mode != 0o555) || checked[f.Path] {
			return errors.New("invalid release member metadata")
		}
		checked[f.Path] = true
	}
	for _, unit := range req.Target.Units {
		if !checked[deploy.ReleaseUnitPath(unit.Name)] || !deploymentDigest(unit.Digest) {
			return fmt.Errorf("unit %s is not pinned by the reviewed release", unit.Name)
		}
	}
	if req.Target.Bundle != nil && !checked[req.BundleManifest] {
		return errors.New("exact Bundle manifest is missing from the reviewed Worker release")
	}
	for _, artifact := range req.Target.Artifacts {
		source := req.Artifacts[artifact.Path]
		relative, err := filepath.Rel(req.Target.Paths.Root, artifact.Path)
		if err != nil || !filepath.IsLocal(relative) || relative == "." || !checked[source] {
			return fmt.Errorf("invalid managed artifact destination %s", artifact.Path)
		}
		first, rest, _ := strings.Cut(relative, string(os.PathSeparator))
		switch first {
		case "current":
			if rest != source {
				return fmt.Errorf("managed artifact in current must match the release path: %s", artifact.Path)
			}
		case "releases", ".deploy-role.env", ".deploy-role.env.credential", roleJournal, ".deploy-target.lock":
			return fmt.Errorf("managed artifact conflicts with the installer at %s", artifact.Path)
		}
		if withinDeployPath(req.Target.Paths.BundleHistory, artifact.Path) ||
			withinDeployPath(req.Target.Paths.Data, artifact.Path) || withinDeployPath(req.Target.Paths.Backups, artifact.Path) {
			return fmt.Errorf("managed artifact would overlap retained role data at %s", artifact.Path)
		}
	}
	return nil
}

func recheckRoleMutation(req roleRequest, o deployobserve.Observation) error {
	if err := checkRoleConfig(req); err != nil {
		return err
	}
	if req.Target.Role == deploy.Worker && req.Plan.Restart == "required" && o.WorkerActivity != "idle" {
		return errors.New("Worker is not idle; drain it and review a fresh plan")
	}
	for _, change := range req.Plan.Changes {
		switch change.Kind {
		case "artifact", "systemd_unit":
			var state, digest string
			if change.Kind == "artifact" {
				for _, p := range o.Paths {
					if p.Path == change.Path {
						state, digest = p.State, p.Digest
					}
				}
			} else {
				for _, u := range o.Units {
					if filepath.Join(req.Target.Paths.UnitDir, u.Name) == change.Path {
						state, digest = u.State, u.Digest
					}
				}
			}
			if (change.Action == deploy.ActionCreate && state != deployobserve.Missing) ||
				(change.Action != deploy.ActionCreate && (state != deployobserve.Present || digest != change.ObservedDigest)) {
				return fmt.Errorf("%s changed since the plan was reviewed", change.Path)
			}
		}
	}
	schema, observed := roleSchemas(req, o)
	if schema != nil && (observed == nil ||
		(schema.Action == "initialize" && observed.State != deployobserve.Missing) ||
		(schema.Action != "initialize" && (observed.State != deployobserve.Present || observed.Version != schema.Observed))) {
		return errors.New("database schema changed since the plan was reviewed")
	}
	for _, retained := range req.Plan.RetainReaders {
		if retained.ReaderTargetID != req.Target.ID {
			continue
		}
		verified := o.Bundle.Path == retained.ReaderPath && o.Bundle.ReaderID == retained.ReaderID &&
			o.Bundle.Digest == retained.BundleDigest && o.Bundle.State == deployobserve.Present
		verified = verified || slices.ContainsFunc(o.Readers, func(r deployobserve.Reader) bool {
			return r.Path == retained.ReaderPath && r.ReaderID == retained.ReaderID &&
				r.Digest == retained.BundleDigest && r.State == deployobserve.Present
		})
		if !verified {
			return fmt.Errorf("retained reader %s changed since review", retained.ReaderID)
		}
	}
	return nil
}

func roleSchemas(req roleRequest, o deployobserve.Observation) (*deploy.SchemaChange, *deployobserve.Schema) {
	if req.Target.Role == deploy.Control {
		return req.Plan.PlatformSchema, o.PlatformSchema
	}
	return req.Plan.WorkerSchema, o.WorkerSchema
}

func deploymentDigest(s string) bool {
	_, digest, ok := strings.Cut(s, ":")
	return ok && strings.HasPrefix(s, "sha256:") && len(digest) == 64 &&
		strings.IndexFunc(digest, func(c rune) bool { return !strings.ContainsRune("0123456789abcdef", c) }) == -1
}

func releaseSHA256(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func releaseDir(req roleRequest) string {
	return filepath.Join(req.Target.Paths.Root, "releases", req.Revision)
}

func withinDeployPath(parent, child string) bool {
	return parent != "" && strings.HasPrefix(child, parent+string(os.PathSeparator))
}

func readDeployState[T any](path string) (T, error) {
	var zero T
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	if !info.Mode().IsRegular() || info.Size() > deployRequestLimit {
		return zero, fmt.Errorf("invalid deployment metadata at %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	return decodeDeployJSON[T](f)
}

func writeRoleJSON(path string, value any, mode os.FileMode) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeRoleFile(path, bytes.NewReader(append(raw, '\n')), mode)
}

func writeRoleFile(path string, content io.Reader, mode os.FileMode) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".sandbox-deploy-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, copyErr := io.Copy(tmp, content)
	if err := errors.Join(copyErr, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncRoleDir(parent)
}

func syncRoleDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func removeRoleJournal(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncRoleDir(filepath.Dir(path))
}

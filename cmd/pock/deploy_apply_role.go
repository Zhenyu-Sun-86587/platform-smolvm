//go:build linux && cgo

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	platformconfig "sandbox-platform/internal/config"
	"sandbox-platform/internal/deploy"
	"sandbox-platform/internal/deployobserve"
	"sandbox-platform/internal/maintenance"
	"sandbox-platform/internal/nodegateway"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/workerclient"
)

func roleFileDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected regular release file %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func receiveRoleStage(in io.Reader, req roleRequest) error {
	dest := releaseDir(req)
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".receiving-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, member := range req.Files {
		h := sha256.New()
		r := &io.LimitedReader{R: in, N: member.Size}
		if err := writeRoleFile(filepath.Join(stage, member.Path), io.TeeReader(r, h), member.Mode); err != nil {
			return err
		}
		if r.N != 0 || fmt.Sprintf("%x", h.Sum(nil)) != member.Digest {
			return fmt.Errorf("release member %s was truncated or has the wrong SHA-256", member.Path)
		}
	}
	if err := sealRoleTree(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	return syncRoleDir(parent)
}

func sealRoleTree(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.Chmod(path, 0o555); err != nil {
				return err
			}
			return syncRoleDir(path)
		}
		return nil
	})
}

func verifyRoleStage(root string, files []roleFile) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o555 {
		return fmt.Errorf("staged release is not an immutable role directory: %s", root)
	}
	for _, member := range files {
		path := filepath.Join(root, member.Path)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode().Perm() != member.Mode || info.Size() != member.Size {
			return fmt.Errorf("installed release member %s differs from the reviewed release", member.Path)
		}
		digest, err := roleFileDigest(path)
		if err != nil {
			return err
		}
		if digest != member.Digest {
			return fmt.Errorf("installed release member %s differs from the reviewed release", member.Path)
		}
	}
	return nil
}

func checkRoleConfig(req roleRequest) error {
	t := req.Target
	if _, _, err := roleServiceIDs(); err != nil {
		return err
	}
	switch t.Role {
	case deploy.Control:
		c, err := platformconfig.Load(t.Paths.Config)
		if err != nil {
			return fmt.Errorf("invalid platform role configuration: %w", err)
		}
		if c.StateDir != t.Paths.Data || c.Database.Path != t.Paths.PlatformDB {
			return errors.New("platform config and deployment paths disagree on data or the registry")
		}
		owner := filepath.Join(filepath.Dir(t.Paths.Config), "owner-password")
		info, err := os.Lstat(owner)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0o077 != 0 {
			return errors.New("stage a private owner-password beside the control configuration before installation")
		}
	case deploy.Worker:
		c, err := nodegateway.LoadConfig(t.Paths.Config)
		if err != nil {
			return fmt.Errorf("invalid Worker Node configuration: %w", err)
		}
		if !withinDeployPath(t.Paths.Data, c.StateDir) {
			return errors.New("Node state directory must be under paths.data")
		}
		cert, _, err := nodeproto.LoadTLS(c.TLS.Certificate, c.TLS.Key, c.TLS.ClientCA)
		if err != nil {
			return fmt.Errorf("invalid Worker mTLS materials: %w", err)
		}
		if err := nodeproto.VerifyCertificateURI(cert.Leaf, nodeproto.WorkerURI(c.Authority)); err != nil {
			return err
		}
		route := findManagedWorkerRoute(t, c.Routes)
		if route == nil {
			return errors.New("Node configuration must select the exact Bundle, reader and managed Worker/Serve sockets")
		}
		instance, err := managedServeInstance(t.Paths.Data)
		if err != nil {
			return err
		}
		if instance != route.InstanceID {
			return errors.New("the Node route must pin the identity of the managed Serve state directory")
		}
	case deploy.Proxy:
		_, err := loadDeployProxy(t.Paths.Config)
		return err
	default:
		return errors.New("invalid managed role")
	}
	return nil
}

func findManagedWorkerRoute(t deploy.Target, routes []nodegateway.RouteConfig) *nodegateway.RouteConfig {
	if t.Bundle == nil {
		return nil
	}
	index := slices.IndexFunc(routes, func(r nodegateway.RouteConfig) bool {
		return r.Bundle == t.Bundle.Digest && r.Reader == t.Bundle.ReaderID && r.Manifest == t.Bundle.Manifest &&
			r.Socket == filepath.Join(t.Paths.Data, "serve.sock") && r.WorkerSocket == filepath.Join(t.Paths.Data, "worker.sock")
	})
	if index < 0 {
		return nil
	}
	return &routes[index]
}

func roleServiceIDs() (int, int, error) {
	account, err := user.Lookup("sandbox-platform")
	if err != nil {
		return 0, 0, errors.New("managed roles require the dedicated sandbox-platform service account")
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil || uid == 0 {
		return 0, 0, errors.New("sandbox-platform must have a non-root numeric service UID")
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil || gid == 0 {
		return 0, 0, errors.New("sandbox-platform must have a non-root numeric service GID")
	}
	return uid, gid, nil
}

func prepareRoleData(t deploy.Target) error {
	if t.Role == deploy.Proxy {
		return os.MkdirAll(t.Paths.Data, 0o755)
	}
	uid, gid, err := roleServiceIDs()
	if err != nil {
		return err
	}
	dir := t.Paths.Data
	if t.Role == deploy.Worker {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		cfg, err := nodegateway.LoadConfig(t.Paths.Config)
		if err != nil {
			return err
		}
		dir = cfg.StateDir
	}
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("role state path is not a directory: %s", dir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".role-data-")
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if err := os.Chown(stage, uid, gid); err != nil {
		return err
	}
	if err := os.Rename(stage, dir); err != nil {
		return err
	}
	return syncRoleDir(filepath.Dir(dir))
}

func advanceRole(ctx context.Context, req roleRequest, tx roleTransaction, journal string) error {
	t := req.Target
	save := func(phase string) error {
		tx.Phase = phase
		return writeRoleJSON(journal, tx, 0o600)
	}
	if tx.Phase == "receiving" {
		if err := prepareRoleData(t); err != nil {
			return err
		}
		for _, dir := range []string{t.Paths.UnitDir, t.Paths.Backups, t.Paths.BundleHistory} {
			if dir != "" {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
		}
		if t.Bundle != nil {
			if err := installRoleBundle(req); err != nil {
				return err
			}
			observed, err := observeManagedRole(ctx, t)
			if err != nil {
				return err
			}
			if observed.Bundle.State != deployobserve.Present {
				return errors.New("installed Worker Bundle failed its exact runtime verification")
			}
			for _, capability := range observed.Capabilities {
				if capability.State != deployobserve.Present {
					return fmt.Errorf("Worker capability %s does not satisfy the installed Bundle: %s", capability.ID, capability.Detail)
				}
			}
		}
		if err := save("staged"); err != nil {
			return err
		}
	}
	if tx.Phase == "staged" {
		if t.Role == deploy.Worker && req.Plan.Restart == "required" {
			observed, err := observeManagedRole(ctx, t)
			if err != nil {
				return err
			}
			if observed.WorkerActivity != "idle" {
				return errors.New("Worker is no longer idle; drain it before resuming the reviewed plan")
			}
		}
		if err := save("stopping"); err != nil {
			return err
		}
	}
	if tx.Phase == "stopping" {
		if req.Plan.ObservedRevision != "" && req.Plan.Restart == "required" {
			args := []string{"--"}
			for _, unit := range req.Plan.Units {
				if unit.Activity == "active" && slices.Contains(t.UnitNames(), unit.Name) {
					args = append(args, unit.Name)
				}
			}
			if len(args) > 1 {
				if err := roleSystemctl(ctx, "stop", args...); err != nil {
					return err
				}
			}
		}
		if err := save("stopped"); err != nil {
			return err
		}
	}
	if tx.Phase == "stopped" {
		schema, _ := roleSchemas(req, deployobserve.Observation{})
		if schema != nil && schema.BackupRequired {
			backupRoot := t.Paths.Backups
			if backupRoot == "" {
				backupRoot = filepath.Join(t.Paths.Root, "backups")
			}
			name := string(t.Role) + "-" + req.Revision
			if err := maintenance.BackupDeployCatalog(ctx, schema.Path, filepath.Join(backupRoot, name), schema.Observed); err != nil {
				return fmt.Errorf("snapshot the stopped %s catalog: %w", t.Role, err)
			}
		}
		if err := save("backed-up"); err != nil {
			return err
		}
	}
	if tx.Phase == "backed-up" {
		if err := selectRoleRelease(req); err != nil {
			return err
		}
		if err := roleSystemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		if err := save("selected"); err != nil {
			return err
		}
	}
	if tx.Phase == "selected" {
		if err := roleSystemctl(ctx, "enable", roleUnitArgs(t)...); err != nil {
			return err
		}
		if err := save("starting"); err != nil {
			return err
		}
	}
	if tx.Phase != "starting" {
		return fmt.Errorf("cannot resume unknown installation phase %q", tx.Phase)
	}
	if err := roleSystemctl(ctx, "start", roleUnitArgs(t)...); err != nil {
		return err
	}
	if err := waitRoleReady(ctx, req); err != nil {
		return err
	}
	if err := writeRoleJSON(t.Paths.InstallState, desiredMarker(req), 0o600); err != nil {
		return err
	}
	return removeRoleJournal(journal)
}

func installRoleBundle(req roleRequest) error {
	dest := filepath.Dir(req.Target.Bundle.Manifest)
	parent := filepath.Dir(dest)
	if parent != req.Target.Paths.BundleHistory ||
		filepath.Base(dest) != strings.TrimPrefix(req.Target.Bundle.Digest, "sha256:") ||
		filepath.Base(req.Target.Bundle.Manifest) != "runtime-bundle.json" {
		return errors.New("Worker Bundle path is not its exact retained history path")
	}
	prefix := filepath.Dir(req.BundleManifest)
	if prefix == "." {
		return errors.New("Worker Bundle must be isolated in a release subdirectory")
	}
	var bundle []roleFile
	for _, file := range req.Files {
		if !withinDeployPath(prefix, file.Path) {
			continue
		}
		file.Path = strings.TrimPrefix(file.Path, prefix+string(os.PathSeparator))
		bundle = append(bundle, file)
	}
	if _, err := os.Lstat(dest); err == nil {
		return verifyRoleStage(dest, bundle)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	source := filepath.Join(releaseDir(req), prefix)
	for _, file := range bundle {
		input, output := filepath.Join(source, file.Path), filepath.Join(stage, file.Path)
		if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
			return err
		}
		// The history verifier requires independent regular files. A hard
		// link to a staged release would make this reader unusable on upgrade.
		if err := copyRoleFile(input, output, file.Mode); err != nil {
			return err
		}
	}
	if err := sealRoleTree(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	return syncRoleDir(parent)
}

func copyRoleFile(src, dest string, mode os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeRoleFile(dest, f, mode)
}

func roleUnitArgs(t deploy.Target) []string {
	var selected []string
	for _, name := range t.UnitNames() {
		if !strings.Contains(name, "@.") {
			selected = append(selected, name)
		}
	}
	return append([]string{"--"}, selected...)
}

func roleSystemctl(ctx context.Context, command string, args ...string) error {
	run, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(run, "systemctl", append([]string{command}, args...)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl %s: %w (%s)", command, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func selectRoleRelease(req roleRequest) error {
	t := req.Target
	env := map[string]string{"SANDBOX_INSTALL_ROOT": t.Paths.Root, "SANDBOX_ROLE_CONFIG": t.Paths.Config, "SANDBOX_ROLE_DATA": t.Paths.Data}
	if t.Role == deploy.Control {
		owner := filepath.Join(filepath.Dir(t.Paths.Config), "owner-password")
		if err := linkRolePath(filepath.Join(t.Paths.Root, ".deploy-role.env.credential"), owner); err != nil {
			return err
		}
		env["SANDBOX_COMPOSIO_NODE"] = filepath.Join(t.Paths.Root, "current", "composio", "bin", "node")
		env["SANDBOX_COMPOSIO_WORKER"] = filepath.Join(t.Paths.Root, "current", "composio", "worker.mjs")
	}
	if t.Role == deploy.Worker {
		bundle := filepath.Dir(t.Bundle.Manifest)
		rolloutHash := sha256.Sum256([]byte(t.ID + ":" + t.Paths.Root))
		env["SMOLVM_GUEST_ROLLOUT_HOST_PORT"] = strconv.Itoa(30000 + (int(rolloutHash[0])<<8|int(rolloutHash[1]))%20000)
		env["SANDBOX_BUNDLE_ROOT"] = bundle
		env["SMOLVM_AGENT_ROOTFS_TAR"] = filepath.Join(bundle, "guest", "oci-rootfs.tar.gz")
		env["XDG_CACHE_HOME"] = filepath.Join(t.Paths.Data, "serve", "cache", filepath.Base(bundle))
		// Deep Serve requires its socket parent to be the state directory
		// or an unused dedicated directory. Keep the Node-facing path stable.
		serveSocket := filepath.Join(t.Paths.Data, "serve.sock")
		if err := linkRolePath(serveSocket, filepath.Join("serve", "serve.sock")); err != nil {
			return err
		}
		env["SMOLVM_LIB_DIR"] = filepath.Join(bundle, "lib")
		env["LD_LIBRARY_PATH"] = filepath.Join(bundle, "lib")
		if overlay := t.Worker.OverlayConfig; len(t.EnabledRouteDomains()) != 0 && overlay != "" {
			env["SANDBOX_WORKER_OVERLAY"] = overlay
			env["SANDBOX_WORKER_NETWORK_NAMESPACE"] = t.Worker.NetworkNamespace
		}
		if bucket := t.Worker.BucketStorage; bucket != nil {
			env["SMOLVM_WORKER_BUCKET_SOCKET"] = bucket.BrokerSocket
			env["SMOLVM_WORKER_BUCKET_CACHE"] = bucket.CacheDir
		}
		if admission := t.Worker.Admission; admission != nil {
			for key, value := range admission.Environment() {
				env[key] = value
			}
		}
	}
	var keys []string
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var data strings.Builder
	for _, key := range keys {
		escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`").Replace(env[key])
		fmt.Fprintf(&data, "%s=\"%s\"\n", key, escaped)
	}
	if err := writeRoleFile(filepath.Join(t.Paths.Root, ".deploy-role.env"), strings.NewReader(data.String()), 0o644); err != nil {
		return err
	}
	stage := releaseDir(req)
	for _, unit := range t.Units {
		src := filepath.Join(stage, deploy.ReleaseUnitPath(unit.Name))
		raw, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if "sha256:"+releaseSHA256(raw) != unit.Digest {
			return fmt.Errorf("release unit %s does not match the reviewed hash", unit.Name)
		}
		if err := writeRoleFile(filepath.Join(t.Paths.UnitDir, unit.Name), strings.NewReader(string(raw)), 0o644); err != nil {
			return err
		}
	}
	for _, artifact := range t.Artifacts {
		source := req.Artifacts[artifact.Path]
		rel, err := filepath.Rel(t.Paths.Root, artifact.Path)
		if err != nil {
			return err
		}
		currentPrefix := "current" + string(os.PathSeparator)
		if strings.HasPrefix(rel, currentPrefix) {
			if strings.TrimPrefix(rel, currentPrefix) != source {
				return fmt.Errorf("artifact %s must use its exact release-relative path below current", artifact.ID)
			}
			continue
		}
		if err := linkRolePath(artifact.Path, filepath.Join(t.Paths.Root, "current", source)); err != nil {
			return err
		}
	}
	return linkRolePath(filepath.Join(t.Paths.Root, "current"), filepath.Join("releases", req.Revision))
}

func linkRolePath(dest, target string) error {
	if selected, err := os.Readlink(dest); err == nil && selected == target {
		return nil
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "next")
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	if err := os.Rename(link, dest); err != nil {
		return err
	}
	return syncRoleDir(parent)
}

func waitRoleReady(ctx context.Context, req roleRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	t := req.Target
	var address, primary string
	var workerRoute *nodegateway.RouteConfig
	switch t.Role {
	case deploy.Control:
		c, err := platformconfig.Load(t.Paths.Config)
		if err != nil {
			return err
		}
		address, primary = c.API.Listen, "sandbox-control@"
	case deploy.Worker:
		c, err := nodegateway.LoadConfig(t.Paths.Config)
		if err != nil {
			return err
		}
		address, primary = c.Listen, "sandbox-node-managed@"
		workerRoute = findManagedWorkerRoute(t, c.Routes)
		if workerRoute == nil {
			return errors.New("Node config no longer has the reviewed managed Worker route")
		}
	case deploy.Proxy:
		c, err := loadDeployProxy(t.Paths.Config)
		if err != nil {
			return err
		}
		address, primary = c.Listen, "sandbox-proxy@"
	}
	schema, _ := roleSchemas(req, deployobserve.Observation{})
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	reachable := func(network, address string) bool {
		conn, err := dialer.DialContext(ctx, network, address)
		if err == nil {
			conn.Close()
		}
		return err == nil
	}
	var unitName string
	for _, unit := range roleUnitArgs(t)[1:] {
		if strings.HasPrefix(unit, primary) {
			unitName = unit
			break
		}
	}
	if unitName == "" {
		return errors.New("primary network listener service is missing")
	}
	var last error
	for ctx.Err() == nil {
		last = nil
		for _, unit := range roleUnitArgs(t)[1:] {
			if last = roleSystemctl(ctx, "is-active", "--", unit); last != nil {
				break
			}
		}
		if last == nil && (!reachable("tcp", address) || !roleOwnsListener(ctx, unitName, address)) {
			last = errors.New("role listener is not ready")
		}
		if last == nil && workerRoute != nil {
			handshake, err := customsmolvm.Probe(ctx, workerRoute.Socket, workerRoute.Bundle, workerRoute.Reader)
			last = err
			if err == nil && handshake.RuntimeInstanceID != workerRoute.InstanceID {
				last = errors.New("Worker Serve identity differs from the configured Node route")
			}
		}
		if last == nil && workerRoute != nil {
			broker := workerclient.Client{Socket: workerRoute.WorkerSocket, Bundle: workerRoute.Bundle}
			if _, err := broker.Health(ctx); err != nil {
				last = fmt.Errorf("Worker broker is not ready: %w", err)
			} else if admission := t.Worker.Admission; admission != nil {
				budget, err := broker.Budget(ctx)
				if err != nil {
					last = fmt.Errorf("Worker admission budget is unavailable: %w", err)
				} else if budget.MemoryOversubscribed == nil || admission.MemoryOversubRatio != nil &&
					*budget.MemoryOversubscribed != (*admission.MemoryOversubRatio > 1) {
					last = errors.New("Worker admission budget does not confirm the configured Runtime settings")
				}
			}
		}
		if last == nil && schema != nil {
			last = maintenance.VerifyDeployCatalog(ctx, schema.Path, schema.Desired)
		}
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("role did not reach the reviewed service/schema readiness: %w", last)
}

func roleOwnsListener(ctx context.Context, unit, address string) bool {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	raw, err := exec.CommandContext(ctx, "systemctl", "show", "--property=MainPID", "--value", "--", unit).Output()
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return false
	}
	pidToken := fmt.Sprintf("pid=%d,", pid)
	raw, err = exec.CommandContext(ctx, "ss", "-H", "-ltnp").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && strings.HasSuffix(fields[3], ":"+port) && strings.Contains(line, pidToken) {
			return true
		}
	}
	return false
}

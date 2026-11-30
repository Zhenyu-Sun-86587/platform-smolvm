// Package deploy defines the managed PVE deployment contract and read-only plans.
package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const Format = 1

type Role string

const (
	Control Role = "control"
	Worker  Role = "worker"
	Proxy   Role = "proxy"
)

type Config struct {
	Format          int         `yaml:"format" json:"format"`
	InstallRevision string      `yaml:"install_revision" json:"install_revision"`
	LockTarget      string      `yaml:"cluster_lock_target" json:"cluster_lock_target"`
	PlatformSchema  int         `yaml:"platform_schema,omitempty" json:"platform_schema,omitempty"`
	WorkerSchema    int         `yaml:"worker_schema,omitempty" json:"worker_schema,omitempty"`
	Release         *ReleasePin `yaml:"release_manifest,omitempty" json:"release_manifest,omitempty"`
	Targets         []Target    `yaml:"targets" json:"targets"`
}

type Target struct {
	ID                  string               `yaml:"id" json:"id"`
	Role                Role                 `yaml:"role" json:"role"`
	SSH                 SSHTarget            `yaml:"ssh" json:"ssh"`
	Paths               ManagedPaths         `yaml:"paths" json:"paths"`
	ConfigDigest        string               `yaml:"config_digest" json:"config_digest"`
	Units               []ManagedUnit        `yaml:"units" json:"units"`
	Bundle              *RuntimeBundle       `yaml:"runtime_bundle,omitempty" json:"runtime_bundle,omitempty"`
	Worker              *WorkerProfile       `yaml:"worker,omitempty" json:"worker,omitempty"`
	TLS                 *TLSReferences       `yaml:"tls,omitempty" json:"tls,omitempty"`
	DNS                 *DNSReference        `yaml:"dns,omitempty" json:"dns,omitempty"`
	Silo                *SiloReference       `yaml:"silo,omitempty" json:"silo,omitempty"`
	ManagedRouteDomains []ManagedRouteDomain `yaml:"managed_route_domains,omitempty" json:"managed_route_domains,omitempty"`
	Artifacts           []Artifact           `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`
}

// SSHTarget identifies an existing VM. SSH credential paths are local references.
type SSHTarget struct {
	Host           string `yaml:"host" json:"host"`
	User           string `yaml:"user" json:"user"`
	Port           int    `yaml:"port,omitempty" json:"port"`
	IdentityFile   string `yaml:"identity_file,omitempty" json:"identity_file,omitempty"`
	KnownHostsFile string `yaml:"known_hosts_file,omitempty" json:"known_hosts_file,omitempty"`
}

type ManagedPaths struct {
	Root          string `yaml:"root" json:"root"`
	Config        string `yaml:"config" json:"config"`
	Data          string `yaml:"data" json:"data"`
	UnitDir       string `yaml:"unit_dir" json:"unit_dir"`
	Lock          string `yaml:"lock" json:"lock"`
	InstallState  string `yaml:"install_state" json:"install_state"`
	PlatformDB    string `yaml:"platform_db,omitempty" json:"platform_db,omitempty"`
	WorkerDB      string `yaml:"worker_db,omitempty" json:"worker_db,omitempty"`
	Backups       string `yaml:"backups,omitempty" json:"backups,omitempty"`
	BundleHistory string `yaml:"bundle_history,omitempty" json:"bundle_history,omitempty"`
}

type ManagedUnit struct {
	Name   string `yaml:"name" json:"name"`
	Digest string `yaml:"digest,omitempty" json:"digest,omitempty"`
}

type RuntimeBundle struct {
	Digest   string `yaml:"digest" json:"digest"`
	ReaderID string `yaml:"state_reader_id" json:"state_reader_id"`
	Manifest string `yaml:"manifest" json:"manifest"`
}

type WorkerProfile struct {
	KernelProfile       string                `yaml:"kernel_profile" json:"kernel_profile"`
	KernelABI           string                `yaml:"kernel_abi,omitempty" json:"kernel_abi,omitempty"`
	KernelRelease       string                `yaml:"kernel_release" json:"kernel_release"`
	RequiredCPUFlags    []string              `yaml:"required_cpu_flags" json:"required_cpu_flags"`
	RequiredClocksource string                `yaml:"required_clocksource" json:"required_clocksource"`
	Disk                *WorkerDisk           `yaml:"disk" json:"disk"`
	NetworkNamespace    string                `yaml:"network_namespace,omitempty" json:"network_namespace,omitempty"`
	OverlayConfig       string                `yaml:"private_network_overlay_config,omitempty" json:"private_network_overlay_config,omitempty"`
	SavedFilesUnit      string                `yaml:"saved_files_unit,omitempty" json:"saved_files_unit,omitempty"`
	BucketStorage       *BucketStorageProfile `yaml:"bucket_storage,omitempty" json:"bucket_storage,omitempty"`
	Admission           *WorkerAdmission      `yaml:"admission,omitempty" json:"admission,omitempty"`
}

type BucketStorageProfile struct {
	BrokerSocket string `yaml:"broker_socket" json:"broker_socket"`
	CacheDir     string `yaml:"cache_dir" json:"cache_dir"`
}

type WorkerDisk struct {
	Path         string `yaml:"path" json:"path"`
	Identity     string `yaml:"identity" json:"identity"`
	MinimumBytes uint64 `yaml:"minimum_bytes" json:"minimum_bytes"`
}

type TLSReferences struct {
	CertificateFile string `yaml:"certificate_file" json:"certificate_file"`
	KeyFile         string `yaml:"key_file" json:"key_file"`
	CAFile          string `yaml:"ca_file,omitempty" json:"ca_file,omitempty"`
}

type DNSReference struct {
	Zone          string `yaml:"zone" json:"zone"`
	CredentialRef string `yaml:"credential_ref" json:"credential_ref"`
}

type SiloReference struct {
	Endpoint      string `yaml:"endpoint" json:"endpoint"`
	Bucket        string `yaml:"bucket" json:"bucket"`
	CAFile        string `yaml:"ca_file,omitempty" json:"ca_file,omitempty"`
	CredentialRef string `yaml:"credential_ref" json:"credential_ref"`
}

type ManagedRouteDomain struct {
	ID      string `yaml:"route_domain_id" json:"route_domain_id"`
	Enabled bool   `yaml:"enabled" json:"enabled"`
}

// Artifact pins a role-specific component for the release handoff.
type Artifact struct {
	ID     string `yaml:"id" json:"id"`
	Path   string `yaml:"path" json:"path"`
	Digest string `yaml:"digest" json:"digest"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var unitPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.@:-]|\\x[0-9a-f]{2})*\.(service|socket|slice|target|timer)$`)
var readerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+/-]{0,511}$`)

func (t Target) UnitNames() []string {
	names := make([]string, 0, len(t.Units))
	for _, unit := range t.Units {
		names = append(names, unit.Name)
	}
	return names
}

func (t Target) EnabledRouteDomains() []string {
	var ids []string
	for _, domain := range t.ManagedRouteDomains {
		if domain.Enabled {
			ids = append(ids, domain.ID)
		}
	}
	return ids
}

func Load(filename string) (Config, error) {
	f, err := os.Open(filename)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	const max = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return Config{}, err
	}
	if len(data) > max {
		return Config{}, errors.New("deployment configuration exceeds 1 MiB")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return Config{}, errors.New("invalid deployment YAML fields, values or syntax")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return Config{}, errors.New("deployment configuration must be one YAML document")
	}
	return normalizeConfig(config)
}

func normalizeConfig(config Config) (Config, error) {
	if config.Format != Format || !idPattern.MatchString(config.InstallRevision) {
		return Config{}, errors.New("deployment format 1 and a valid install_revision are required")
	}
	if len(config.Targets) == 0 || len(config.Targets) > 64 {
		return Config{}, errors.New("deployment requires one to 64 targets")
	}
	if config.PlatformSchema < 0 || config.WorkerSchema < 0 {
		return Config{}, errors.New("desired database schema versions must be positive when specified")
	}
	if config.Release != nil && (!validPath(config.Release.Path) || !digestPattern.MatchString(config.Release.Digest)) {
		return Config{}, errors.New("release_manifest requires an absolute controller path and SHA-256 pin")
	}
	config.Targets = append([]Target(nil), config.Targets...)
	seen := make(map[string]bool)
	for i := range config.Targets {
		target := &config.Targets[i]
		if !idPattern.MatchString(target.ID) || seen[target.ID] {
			return Config{}, errors.New("deployment targets require distinct valid IDs")
		}
		seen[target.ID] = true
		if err := normalizeTarget(target, config); err != nil {
			return Config{}, fmt.Errorf("target %s: %w", target.ID, err)
		}
	}
	sort.Slice(config.Targets, func(i, j int) bool { return config.Targets[i].ID < config.Targets[j].ID })
	if config.LockTarget == "" {
		config.LockTarget = config.Targets[0].ID
		for _, target := range config.Targets {
			if target.Role == Control {
				config.LockTarget = target.ID
				break
			}
		}
	}
	if !seen[config.LockTarget] {
		return Config{}, errors.New("cluster_lock_target must identify a configured target")
	}
	return config, nil
}

func normalizeTarget(t *Target, config Config) error {
	if t.Role != Control && t.Role != Worker && t.Role != Proxy {
		return errors.New("expected role control, worker or proxy")
	}
	if t.SSH.Port == 0 {
		t.SSH.Port = 22
	}
	if !validHost(t.SSH.Host) || !idPattern.MatchString(t.SSH.User) || t.SSH.Port < 1 || t.SSH.Port > 65535 ||
		!optionalPath(t.SSH.IdentityFile) || !optionalPath(t.SSH.KnownHostsFile) {
		return errors.New("invalid SSH host, user, port or credential file reference")
	}
	if err := validatePaths(t.Paths, t.Role, config); err != nil {
		return err
	}
	if !digestPattern.MatchString(t.ConfigDigest) {
		return errors.New("config_digest must be a lowercase SHA-256 pin")
	}
	if t.Role == Worker && t.Bundle == nil {
		return errors.New("Worker requires a pinned RuntimeBundle and reader")
	}
	if t.Bundle != nil && (!digestPattern.MatchString(t.Bundle.Digest) || !readerPattern.MatchString(t.Bundle.ReaderID) ||
		!validPath(t.Bundle.Manifest)) {
		return errors.New("runtime_bundle requires a SHA-256 digest, an exact reader ID and an absolute manifest path")
	}
	if (t.Role == Worker) != (t.Worker != nil) {
		return errors.New("worker profile is required on the Worker role")
	}
	if t.Worker != nil {
		worker := *t.Worker
		worker.RequiredCPUFlags = sorted(worker.RequiredCPUFlags, func(a, b string) bool { return a < b })
		t.Worker = &worker
		if err := validateWorker(worker); err != nil {
			return err
		}
		if worker.Admission != nil {
			if err := worker.Admission.validate(); err != nil {
				return err
			}
		}
	}
	if err := t.validateRouteDomains(); err != nil {
		return err
	}
	if err := t.validateManagedFiles(); err != nil {
		return err
	}
	if t.Worker != nil {
		if unit := t.Worker.SavedFilesUnit; unit != "" && (!strings.HasSuffix(unit, ".service") ||
			strings.Contains(unit, "@.") || !slices.Contains(t.UnitNames(), unit)) {
			return errors.New("saved_files_unit must name a concrete managed Worker service")
		}
		if bucket := t.Worker.BucketStorage; bucket != nil && (!validPath(bucket.BrokerSocket) ||
			len(bucket.BrokerSocket) > 107 || !within(t.Paths.Data, bucket.CacheDir) ||
			bucket.BrokerSocket == bucket.CacheDir || within(bucket.CacheDir, bucket.BrokerSocket)) {
			return errors.New("bucket_storage requires an absolute Unix socket path and a separate cache directory below Worker data")
		}
	}
	if err := t.validateReferences(); err != nil {
		return err
	}
	t.Units = sorted(t.Units, func(a, b ManagedUnit) bool { return a.Name < b.Name })
	t.Artifacts = sorted(t.Artifacts, func(a, b Artifact) bool { return a.ID < b.ID })
	t.ManagedRouteDomains = sorted(t.ManagedRouteDomains, func(a, b ManagedRouteDomain) bool { return a.ID < b.ID })
	return nil
}

func validatePaths(p ManagedPaths, role Role, config Config) error {
	for _, value := range []string{p.Root, p.Config, p.Data, p.UnitDir, p.Lock, p.InstallState} {
		if !validPath(value) {
			return errors.New("managed root, config, data, unit directory, lock and install state require canonical absolute paths")
		}
	}
	if !within(p.Root, p.InstallState) || !within(p.Root, p.Lock) {
		return errors.New("install state and lock must be below the managed root")
	}
	if !optionalPath(p.BundleHistory) || !optionalPath(p.Backups) {
		return errors.New("bundle history and backups require canonical absolute paths")
	}
	if (role == Control && (config.PlatformSchema < 1 || !within(p.Data, p.PlatformDB))) || (role != Control && p.PlatformDB != "") {
		return errors.New("the Control role requires its desired platform_schema and platform_db below data")
	}
	if (role == Worker && (config.WorkerSchema < 1 || !within(p.Data, p.WorkerDB))) || (role != Worker && p.WorkerDB != "") {
		return errors.New("the Worker role requires its desired worker_schema and worker_db below data")
	}
	return nil
}

func validateWorker(w WorkerProfile) error {
	if !idPattern.MatchString(w.KernelProfile) || !idPattern.MatchString(w.KernelRelease) || !idPattern.MatchString(w.RequiredClocksource) ||
		len(w.RequiredCPUFlags) == 0 || w.Disk == nil || !validPath(w.Disk.Path) ||
		!strings.HasPrefix(w.Disk.Path, "/dev/") || !validDiskIdentity(w.Disk.Identity) || w.Disk.MinimumBytes == 0 ||
		!optionalPath(w.NetworkNamespace) || !optionalPath(w.OverlayConfig) ||
		(w.KernelABI != "" && !idPattern.MatchString(w.KernelABI) && !digestPattern.MatchString(w.KernelABI)) {
		return errors.New("Worker requires an exact kernel profile and release, CPU flags, clocksource and disk path, identity and size")
	}
	if (strings.Contains(w.KernelProfile, "cow") || strings.Contains(w.KernelProfile, "canary")) && w.KernelABI == "" {
		return errors.New("the selected Worker kernel profile requires kernel_abi")
	}
	last := ""
	for _, flag := range w.RequiredCPUFlags {
		if !idPattern.MatchString(flag) || flag == last {
			return errors.New("Worker requires distinct valid required_cpu_flags")
		}
		last = flag
	}
	return nil
}

func validDiskIdentity(value string) bool {
	kind, identity, ok := strings.Cut(value, ":")
	if !ok || identity == "" || identity == "." || identity == ".." || path.Base(identity) != identity ||
		strings.Contains(identity, "\\") || strings.IndexFunc(identity, unicode.IsControl) >= 0 {
		return false
	}
	switch strings.ToLower(kind) {
	case "by-id", "uuid", "partuuid", "label":
		return true
	default:
		return false
	}
}

func (t Target) validateRouteDomains() error {
	if t.Role == Proxy && len(t.ManagedRouteDomains) != 0 {
		return errors.New("managed route domain opt-ins require a Control or Worker role")
	}
	seen := make(map[string]bool)
	active := 0
	for _, domain := range t.ManagedRouteDomains {
		if !idPattern.MatchString(domain.ID) || seen[domain.ID] {
			return errors.New("Worker route domain opt-ins require distinct valid IDs")
		}
		seen[domain.ID] = true
		if domain.Enabled {
			active++
		}
	}
	if t.Worker != nil && (active > 1 || (active == 1 && (t.Worker.NetworkNamespace == "" || t.Worker.OverlayConfig == ""))) {
		return errors.New("an enabled route domain requires the Worker namespace and private-network overlay config, with at most one domain enabled per Worker")
	}
	return nil
}

func (t Target) validateManagedFiles() error {
	if len(t.Units) == 0 || len(t.Units) > 32 || len(t.Artifacts) > 64 {
		return errors.New("expected one to 32 managed units and at most 64 artifact pins")
	}
	files := make(map[string]bool)
	for _, file := range []string{t.Paths.Config, t.Paths.Lock, t.Paths.InstallState, t.Paths.PlatformDB, t.Paths.WorkerDB} {
		if file != "" && files[file] {
			return errors.New("managed file paths must be distinct")
		}
		files[file] = true
	}
	for _, unit := range t.Units {
		file := path.Join(t.Paths.UnitDir, unit.Name)
		if len(unit.Name) > 255 || !unitPattern.MatchString(unit.Name) || (unit.Digest != "" && !digestPattern.MatchString(unit.Digest)) || files[file] {
			return errors.New("expected distinct valid systemd unit names and optional SHA-256 pins")
		}
		files[file] = true
	}
	if t.Bundle != nil {
		if files[t.Bundle.Manifest] {
			return errors.New("RuntimeBundle manifest conflicts with a managed file")
		}
		files[t.Bundle.Manifest] = true
	}
	if t.Worker != nil && t.Worker.OverlayConfig != "" {
		if files[t.Worker.OverlayConfig] {
			return errors.New("Worker overlay config conflicts with a managed file")
		}
		files[t.Worker.OverlayConfig] = true
	}
	ids := make(map[string]bool)
	for _, artifact := range t.Artifacts {
		if !idPattern.MatchString(artifact.ID) || ids[artifact.ID] || !within(t.Paths.Root, artifact.Path) ||
			!digestPattern.MatchString(artifact.Digest) || files[artifact.Path] {
			return errors.New("artifacts require distinct IDs, SHA-256 pins and unique paths below the managed root")
		}
		ids[artifact.ID], files[artifact.Path] = true, true
	}
	for _, dir := range []string{t.Paths.Root, t.Paths.Data, t.Paths.UnitDir, t.Paths.BundleHistory, t.Paths.Backups} {
		if dir != "" && files[dir] {
			return errors.New("managed directory path conflicts with a managed file")
		}
	}
	return nil
}

func (t Target) validateReferences() error {
	if t.TLS != nil && (!validPath(t.TLS.CertificateFile) || !validPath(t.TLS.KeyFile) ||
		t.TLS.CertificateFile == t.TLS.KeyFile || !optionalPath(t.TLS.CAFile)) {
		return errors.New("TLS requires distinct certificate and key file references and an optional CA file reference")
	}
	if t.DNS != nil && (!validHost(t.DNS.Zone) || !validCredentialRef(t.DNS.CredentialRef)) {
		return errors.New("DNS requires a zone name and a file: or env: credential reference")
	}
	if t.Silo != nil && (!validSiloEndpoint(t.Silo.Endpoint) || !validSiloBucket(t.Silo.Bucket) ||
		!optionalPath(t.Silo.CAFile) || !validCredentialRef(t.Silo.CredentialRef)) {
		return errors.New("Silo requires an HTTPS or loopback HTTP endpoint, bucket, optional CA file and a file: or env: credential reference")
	}
	return nil
}

func optionalPath(value string) bool { return value == "" || validPath(value) }

func validPath(value string) bool {
	return path.IsAbs(value) && value != "/" && path.Clean(value) == value &&
		!strings.Contains(value, "\\") && strings.IndexFunc(value, unicode.IsControl) < 0
}

func within(parent, child string) bool {
	return validPath(child) && strings.HasPrefix(child, parent+"/")
}

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
var envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var siloBucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var siloPathPart = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

func validHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !hostnamePattern.MatchString(label) {
			return false
		}
	}
	return true
}

func validSiloEndpoint(value string) bool {
	u, err := url.Parse(value)
	if err != nil || !validHost(u.Hostname()) || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawPath != "" || u.Opaque != "" {
		return false
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && (u.Scheme != "http" || !ip.Unmap().IsLoopback()) {
		return false
	}
	base := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	if base == "" {
		return u.Path == "" || u.Path == "/"
	}
	if len(base) >= 1024 {
		return false
	}
	for _, part := range strings.Split(base, "/") {
		if part == "." || part == ".." || !siloPathPart.MatchString(part) {
			return false
		}
	}
	return true
}

func validSiloBucket(value string) bool {
	_, err := netip.ParseAddr(value)
	return err != nil && siloBucketPattern.MatchString(value) && !strings.Contains(value, "..")
}

func validCredentialRef(value string) bool {
	scheme, reference, _ := strings.Cut(value, ":")
	return (scheme == "file" && validPath(reference)) || (scheme == "env" && envPattern.MatchString(reference))
}

func sorted[T any](values []T, less func(T, T) bool) []T {
	result := append([]T(nil), values...)
	sort.Slice(result, func(i, j int) bool { return less(result[i], result[j]) })
	return result
}

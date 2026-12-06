# Pocket release and maintenance

## 自托管安装

在 Linux x86-64 服务器的终端里运行这一行，进入安装向导。

```sh
curl -fsSL https://github.com/Zhenyu-Sun-86587/platform-smolvm/releases/latest/download/setup.sh | sudo bash
```

脚本下载并核验单文件 Go 安装器。向导会根据所选角色下载对应的发布包，适用于全量安装、独立控制面和独立计算节点。已经是 root 时可以直接用 `bash`。自动化可以用 `sudo bash -s -- --yes` 传参，带 `--dry-run` 可先查看计划。

## Managed releases

Build the platform binaries on Linux x86-64 with CGO from a clean checkout of the release commit. Set the build version with `-ldflags "-X sandbox-platform/internal/buildinfo.Version=$version"` and keep Go VCS metadata. The managed inputs JSON specifies absolute paths to the following build inputs.

| Key | Contents |
| --- | --- |
| `source_commits` | Full commits for `platform`, `runtime`, `libkrun`, `libkrunfw`, and `worker_kernel_archive` |
| `worker_kernel_archive_source` | The clean Worker kernel archive checkout at its pinned commit |
| `runtime_bundle` | The verified Bundle directory with measured OCI and Debian System Guest evidence, including the exact `platformd` digest |
| `components` | A map from release-relative names to files. Include `bin/platformd`, `bin/sandboxctl`, `bin/sandbox-node`, `guest/bin/{sandboxctl,sandbox-git-credential,sandbox-agent-session,taskd,taskctl,task-runner}`, `guest/packages/{automation,client}.tgz`, and `composio/bin/node` |
| `composio_node_modules` | Production npm dependencies installed with the Composio Worker lockfile |

```sh
packaging/install/archive-release.sh "$version" --managed /path/to/inputs.json ./releases
(cd releases && sha256sum -c "sandbox-platform-$version-linux-amd64.tar.gz.sha256")
```

Use the format 2 release manifest and its SHA-256 from your trusted release channel. Start from the archive's included `deploy.example.yaml`. Put the absolute manifest path and digest under `release_manifest` in the deployment configuration. Set `install_revision` to a unique identifier for these release and configuration bytes. Use the exact Platform and Worker schemas, Bundle and reader shown in the manifest. A Worker Bundle path uses `paths.bundle_history/<digest without sha256:>/runtime-bundle.json`.

Stage each service configuration at the target's `paths.config` and pin its SHA-256. Use file references for TLS, SSH and Silo material. The installer uses strict OpenSSH host-key verification and a privileged target session. A non-root SSH user needs `sudo -n`. Provision the `sandbox-platform` service account on the selected VMs. For a fresh control role, put a mode 0600 `owner-password` file beside its configuration. For the Worker, point NodeGateway at `paths.data/serve.sock`, `paths.data/worker.sock` and the exact installed Bundle. The Worker catalog is `paths.data/worker/catalog.sqlite`. A proxy needs `listen`, `upstream` and, for TLS, `tls_cert_file` and `tls_key_file` in its role configuration.

On the Worker, initialize the private Serve state before pinning its identity in the role configuration. Set `worker_data` to the target's `paths.data` and run the verified release's Runtime on that target.

```sh
sudo ./runtime/smolvm --state-dir "$worker_data/serve" machine ls
sudo sed -n '3p' "$worker_data/serve/.smolvm-deep-state-v1"
```

Use the printed identity for the Node route's `instance_id`. Keep that state directory during upgrades. Stop prior service units before adopting a legacy installation that uses other unit names.

For every selected unit, pin the release template's file digest. Derive the instance with `systemd-escape --path "$role_root/.deploy-role.env"`. The managed service templates are `sandbox-control@.service`, `sandbox-worker@.service`, `sandbox-worker-serve@.service`, `sandbox-node-managed@.service` and `sandbox-proxy@.service`. Declare the Worker kernel profile already booted inside the Worker VM and review the actual KVM, kernel, CPU, clock and existing disk probes. A Worker upgrade that requires a restart needs an idle Worker. Drain or migrate its workload before reviewing the plan.

A Worker Runtime with oversubscription support accepts optional `worker.admission` settings in the managed configuration. The three ratios default to `1.0`. Ratio changes require a new installation revision and Worker restart. Logical allocation is tracked independently of physical disk free space and VM memory headroom. Set the disk floor for the catalog filesystem. With storage oversubscribed, the implicit floor is 15% of the filesystem. The original 1:1 behavior applies when the ratio is `1.0` and no floor is configured. The Worker pauses admission above normal pressure and can hibernate an eligible execution. An execution stopped under emergency pressure requires an explicit Start.

Pin the release's `smolvmdeep.slice` on the Worker. The slice starts before the broker and limits transient Guest scopes to 75% of Worker VM memory using `MemoryMax`. The top-level `MemoryHigh` is unlimited. Broker and Serve run in `system.slice` so the Guest slice cap leaves memory for the control services.

```sh
./install.sh --managed plan --config deploy.yaml --observations observations.json --json > plan.json
plan_digest=$(jq -er .plan_digest plan.json)
./install.sh --managed apply --config deploy.yaml --plan plan.json --plan-digest "$plan_digest" --json
./install.sh --managed status --config deploy.yaml --observations fresh-observations.json --json
```

Apply acquires the cluster installer lock and checks the role configuration digest, installation revision, release membership and current observations against the approved plan. Repeat apply with the same inputs to check the installed revision. If apply reports an interrupted installation, retain the plan and release bytes and pass `--resume` with the original digest. The per-role transaction resumes from its saved phase. Keep the Platform and Worker catalog backups and their retained Bundle directories. To select an earlier compatible release, prepare a new plan and a distinct revision. If the desired binaries cannot read the migrated schema, stop the affected services and use their corresponding pre-upgrade catalog backups with the existing maintenance recovery procedure.

## Legacy single-host releases

Build on Linux x86_64 with Go, a C compiler, jq, and a prepared managed Docker-save archive. The Guest template builder is in [guest/templates/managed](../../guest/templates/managed).

```sh
packaging/install/make-release.sh 0.1.0 /path/to/debian-managed.tar ./release-0.1.0
./release-0.1.0/install.sh --plan --manifest ./release-0.1.0/release-manifest.json \
  --config ./release-0.1.0/config.example.yaml
```

The release manifest records the platform binaries, migration version, template, units and helpers. The runtime manifest pins the official smolvm 1.37.1 Linux x86_64 archive and bundled components. Install from an authenticated copy of the platform release. The SHA-256 checks verify integrity against those pins. [Official smolvm release](https://github.com/smol-machines/smolvm/releases/tag/v1.37.1)

The default archive for a release is `debian-managed-v1-r3.tar`, SHA-256 `ad5b45167c999b4af5a845de918aff0f6c14d30544c4cadfd32c8aead95f1c64`. The two-argument build looks for the verified archive in `/var/lib/smolvm-phase1-images` or in `SANDBOX_MANAGED_TEMPLATE_DIR` if set. Installed assets use the digest-derived image filename. The installed template catalog exposes the same digest, profile, and evidence. The verified r3 definition is catalog version 2 with ID `debian-managed-ad5b45167c99-v2`. Upgrades retain prior immutable template definitions and the machines that reference them.

```sh
SANDBOX_MANAGED_TEMPLATE_DIR=/path/to/verified-artifacts \
  packaging/install/make-release.sh 0.1.0 ./release-0.1.0
```

The explicit three-argument build also accepts other archives. The builder assigns verified capabilities only to exact digests recorded for the pinned runtime and architecture. A newly built archive with a different SHA-256 starts with an empty capability declaration. [Managed archive evidence registry](../managed-template-gates.json) · [Managed template verification](LOCAL_GUEST_EVIDENCE.md)

Build a self-contained release archive and checksum from a committed source tree. The archive includes the pinned official runtime for offline installation and identifies the source commit in BUILD-INFO.json.

```sh
packaging/install/archive-release.sh 0.1.0 /path/to/smolvm-1.37.1-linux-x86_64.tar.gz .build/releases
cd .build/releases
sha256sum -c sandbox-platform-0.1.0-linux-amd64.tar.gz.sha256
tar -xzf sandbox-platform-0.1.0-linux-amd64.tar.gz
```

The optional fourth argument selects a Git reference. The default is the current commit.

## Managed PVE inventory and plan

Use the managed deployment configuration to describe existing control, Worker and proxy VMs. Set the SSH address and managed paths per VM, the expected configuration and artifact SHA-256 pins, and the proposed installation revision. A Worker also needs its exact RuntimeBundle and state reader, kernel profile, clock and CPU requirements, and block device identity. Declare an authorized Worker namespace and overlay configuration for each enabled private route domain. TLS files and DNS or Silo credentials are represented by references. [Managed deployment example](deploy.example.yaml)

Run local observation on the named VM. Keep one report per target and use the resulting records to review a multi-VM plan from one machine.

```sh
sandboxctl deploy inventory --config deploy.yaml --target control-a \
  --local-target control-a --json > control-a.json
sandboxctl deploy inventory --config deploy.yaml --target worker-a \
  --local-target worker-a --json > worker-a.json
sandboxctl deploy inventory --config deploy.yaml --target proxy-a \
  --local-target proxy-a --json > proxy-a.json

jq -s '{format: 1, targets: (map(.targets[]
  | select(.observed.recorded != null)
  | {key: .desired.id, value: .observed.recorded}) | from_entries)}' \
  control-a.json worker-a.json proxy-a.json > observations.json
sandboxctl deploy plan --config deploy.yaml --observations observations.json --json
```

The local target flag identifies the VM that runs the command. It reads local files, catalogs, unit status and the selected Worker probes. Combine reports from the VMs you administer using the same deployment configuration. Repeated `--target` or `--role` options select multiple values, and using both selects their intersection. Keep the cluster lock target's observation available for any plan selection.

For a managed release pin, catalog probes can read a stable copy of an active SQLite WAL from private scratch space. They report unknown when the catalog changes during the copy or a rollback journal is present. A legacy plan reports unknown for either nonempty journal. An unreadable catalog or installation lock also produces an incomplete observation.

For a Worker that will serve saved files, set `worker.saved_files_unit` to the managed Worker service and select Worker schema 35 or later. The local observation inspects the service's mount namespace prerequisites, loop-control device and saved-reader tools. Use the enrolled Worker ID as the deployment target ID so a saved view's exact reader is matched to its original Worker.

`worker.bucket_storage` optionally records the proposed protected local broker socket and rebuildable cache below Worker data. The plan checks those paths and the indexed libkrun range export. Bucket production plans remain blocked pending broker lifecycle, conversion and remote-commit verification.

Inventory returns 0 when its observations are complete and 3 when observations are unavailable. Plan returns 0 when its observed prerequisites permit the proposed changes and 4 when findings block the proposed changes. Status 2 indicates invalid inputs. Review the reported installation revisions, lock, file and unit changes, independent schema backups and migrations, reader retention, and Worker drain or downtime before approving a later apply. The plan includes digests of the configuration, normalized evidence, and plan. Collect current evidence and produce a new plan when the configuration or installation changes.

The existing release installer continues to take its own configuration. Use its documented `install.sh --plan` invocation for checksum and host preflight.

## Install

Prepare an owner password file with mode 0600 and an operator configuration based on the included example. The example binds management to loopback on port 8443. Configure TLS and a distinct management origin before changing that bind to a public address. The units expect the fixed runtime and platform directories in the example.

```sh
sudo ./release-0.1.0/install.sh \
  --manifest ./release-0.1.0/release-manifest.json \
  --config ./release-0.1.0/config.example.yaml \
  --owner-password-file /secure/path/owner-password
sudo sandboxctl doctor --json
```

Use `--runtime-archive /path/to/smolvm-1.37.1-linux-x86_64.tar.gz` for an offline install. The same digest check applies. Systemd runs platformd as `sandbox-platform` and smolvm serve as root with native VM scopes and its per-VM UID isolation. The full runtime API stays on `/run/smolvm-platform/api.sock`. The separate local status socket accepts a single platform-generated machine name and runs the fixed public read-only smolvm status query as the runtime owner. The platform service account is the only named peer allowed by that helper.

### Service domains and independent restore verification

For a deployment using HTTPS, configure the management origin and the application domain separately. Point the management DNS record and the wildcard service record at the gateway. The TLS certificate must cover both the management hostname and `*.apps.example.test` in this example. The external listener can use port 443 directly or forward it to the platform listener while preserving the original TLS authority.

```yaml
api:
  listen: 127.0.0.1:8443
  public_origin: https://console.example.test
  tls_cert_file: /etc/sandbox-platform/tls/server.pem
  tls_key_file: /etc/sandbox-platform/tls/server.key
gateway:
  apps_domain: apps.example.test
  client_ca_file: /etc/sandbox-platform/tls/client-ca.pem
  client_ca_key_file: /etc/sandbox-platform/tls/client-ca.key
  tcp_mtls_port_range: [21000, 21063]
```

The client CA signs service-scoped CSRs for TCP mTLS. Keep the private files readable by the installed platform service account and restrict other users. TCP mTLS binds its allocated port on the address configured for the API listener. DNS, TLS material and external port forwarding belong to the deployment.

To enable [native OpenSSH](../../cmd/sandboxctl/USAGE.md#managed-openssh), add `gateway.ssh.listen_ip` and `gateway.ssh.port_range`. HTTPS and OpenSSH share the same per-machine hostname under `gateway.apps_domain`. Forward the SSH port range as raw TCP from the wildcard DNS destination to the SSH listener; it does not go through the HTTPS reverse proxy. There is no separate SSH DNS domain.

The shared hostnames are based on machine names. Previous ID-based URLs no longer route; update any custom-domain CNAMEs or private DNS records to the new target shown in the machine's networking settings.

If a reverse proxy serves a different, publicly trusted TLS certificate for `api.public_origin`, set `api.pair_code_use_system_trust: true`. Pair codes then use normal client certificate verification rather than pinning the backend leaf. Leave this off for direct self-hosted deployments that rely on certificate pins.

Checksum verification uses the local signed catalog. For an online test restore, configure `runtime.verify_socket` with the private socket of a separate smolvm 1.37.1 serve instance. Give the verifier its own data directory, socket and guest-rollout port, and grant the platform service account access to that socket. The verifier imports into a temporary named candidate, checks the recovered guest and disposes of the candidate. A single-runtime installation reports the missing verification prerequisite.


## Backup and recovery

The output directory must be new. Path selection is local to the administrator. A backup contains a consistent SQLite copy, the operator configuration, and the signed standalone artifacts referenced by ready catalog entries. Preserve the owner bootstrap credential, trusted signer configuration and any private recovery keys separately in encrypted operator storage.

```sh
sudo sandboxctl admin backup create --output /mnt/sandbox-backup/release-backup
sudo sandboxctl admin backup verify --archive /mnt/sandbox-backup/release-backup
sudo sandboxctl diagnostics export --output /var/tmp/sandbox-diagnostics.zip
```

Restore uses the installation marker and takes the same writer lock as platformd. Keep the installation identity, config and trusted signer material with your recovery procedure. The restore preserves a copy of the current DB and artifacts, rotates the control epoch, and holds older unfinished operations for recovery with unknown effects. Run the maintenance gate with the daemon stopped.

```sh
sudo systemctl stop platformd.service
sudo sandboxctl admin maintenance enter --reason database-recovery
sudo sandboxctl admin backup restore --archive /mnt/sandbox-backup/release-backup \
  --rollback-output /mnt/sandbox-backup/before-recovery
sudo systemctl start platformd.service
sudo sandboxctl doctor --json
```

Review the observed runtime machines, task state and unfinished operations while the gate is active. Then stop platformd, run `sudo sandboxctl admin maintenance exit`, and start it again.

## Upgrade and uninstall

Keep the verified release bundle available. The installed updater accepts platform releases for the pinned runtime. It refuses a lower database schema. Binary rollback requires matching schema and runtime versions. For a failed schema-changing upgrade, keep the maintenance gate in place and use the pre-upgrade backup with its compatible binaries.

```sh
sudo sandboxctl admin upgrade plan --manifest ./release-0.1.1/release-manifest.json
sudo systemctl stop platformd.service
sudo sandboxctl admin maintenance enter --reason release-upgrade
sudo sandboxctl admin backup create --output /mnt/sandbox-backup/before-upgrade
sudo sandboxctl admin upgrade apply --manifest ./release-0.1.1/release-manifest.json \
  --backup /mnt/sandbox-backup/before-upgrade
sudo sandboxctl doctor --json
```

Use `sudo sandboxctl admin upgrade rollback --to 0.1.0 --backup /mnt/sandbox-backup/before-upgrade` for a compatible installed release. After review, stop platformd, exit maintenance, and start the service.

```sh
sudo /opt/sandbox-platform/libexec/install-release --uninstall
```

Uninstall disables and removes the platform service and installed CLI link. It retains versioned release assets, platform data and configuration, runtime service and data, and backup files. An explicitly selected data-preserving reinstall uses `--reuse-data` and an unused release version.

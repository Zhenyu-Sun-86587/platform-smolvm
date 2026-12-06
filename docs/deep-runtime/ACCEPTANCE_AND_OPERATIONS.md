# 验收与运维

## 冻结候选

记录五个仓库的源提交、平台与 Worker schema、Bundle digest 和 reader ID、Guest 模板摘要、Worker 启动内核、客户端制品摘要以及测试配置。开发机取证、独立 KVM Worker 验收与生产部署分别记录环境和覆盖范围。[源码与预检](checkout.md) · [Bundle 合同](../../packaging/deep/bundle.md)

先做只读隔离预检和安装 `--plan`，再用隔离部署验证升级、备份及回退。旧保存点恢复沿用其实际兼容 reader、Bundle 和盘代际。记录显式卷冲突策略及真实恢复结果。[安装与回退](../../packaging/install/README.md) · [备份](BACKUPS.md)

在共享开发机上，重构建使用平台 Git common dir 内 `polish-coordination/heavy.lock`。KVM 和时序、网络或压力实验取得该锁后再取得 `worker-lab.lock`，按实际准入预算启动测试 Guest。

## 常用回归

从平台仓库运行窄验证。完整生产候选使用[端到端检查清单](production-handoff-2026-11-27.md)。

```sh
go test -p 1 ./...
python3 -B -m unittest discover -s packaging/deep -p test_preflight.py -v
python3 -B tests/integration/release_paths.py -v
```

| 场景 | 现行夹具或合同 | 关键观察 |
| --- | --- | --- |
| CLI 与文件 | [CLI 端到端](../../tests/integration/polish_cli_kvm.py)、[产品与文件](../../tests/integration/polish_product.py)、[文件执行围栏](../../tests/integration/polish_file_fence.py) | 校验文件 SHA-256、上限、取消、执行代际和未知结果。受理、操作完成、Guest 可执行与服务可访问各有证据。 |
| Live Fork 与父机连接 | [Kernel CoW](../../tests/integration/kernel_cow_fork.py)、[批次重试](../../tests/integration/batch_recovery_kvm.py)、[父机流与凭据](../../tests/integration/guest_control_kvm.py) | 双子继承同一点并独立写入。原父机流继续，子机独立授权。失败子项按原捕获和原操作对账。 |
| 卷和保存点 | [多盘恢复](../../tests/integration/installed_multidisk_phase_kvm.py)、[历史 StatePoint](../../tests/integration/statepoint_history_kvm.py)、[卷生命周期](../../tests/integration/volume_product_kvm.py) | 校验盘代和捕获配置、同机回滚与从点建机、卷冲突和历史 reader。 |
| 网络和服务 | [Guest 发布切点](../../tests/integration/owned_gate_cut_kvm.py)、[Worker 网络恢复](../../tests/integration/worker_network_recovery_kvm.py)、[服务 revision](../../tests/integration/service_revision_kvm.py)、[托管 SSH](../../tests/integration/managed_ssh_access.py) | 校验执行、服务修订和绑定代际。顺序 Fork 后核对 UDP 回执，服务请求重连后按原效果对账。 |
| 生命周期与观察 | [空闲策略](../../tests/integration/lifecycle_idle_kvm.py)、[运行租约](../../tests/integration/lifecycle_lease_ui_kvm.py)、[指标代际](../../tests/integration/polish_metrics_epoch.py) | 被动 inventory、状态、metrics 和服务观察保持被动。等待模型响应的活动受保护，用户显式 Live Fork 保留独立准入。 |
| Worker 和发行 | [Worker 证书登记](WORKER-ENROLLMENT.md)、[多节点 N01–N18](multi-node-v1.md)、[整机升级重启夹具](../../tests/integration/release_host_reboot.py) | 区分同机回环和跨物理宿主。失联期间只向原归属 Node 查操作，核对心跳、保留资源和恢复结果。 |

真实 KVM 夹具需明确指定已构建的二进制、校验过的 Bundle/模板和可回收的测试资源。操作超时按原 operation ID 查询，未知写入保留原幂等键和前置条件。记录测试日志或回执的位置、候选 SHA、实际通过/未验证项和资源清理结果。[CLI 等待和错误合同](cli-workflows.md)

## Publishing and installing layered self-host releases

Stage the final runtime, `platformd` and the final sparse ext4 archive at `guest/system-debian.tar.gz` (one member, `system-debian.ext4`). Measure those exact bytes on a dedicated Linux KVM Worker with systemd, a static C toolchain, and support for isolated mounts and network namespaces. Keep the logs with the candidate's other release evidence:

```sh
sudo python3 -B packaging/install/selfhost/measure-selfhost.py \
  --artifacts-dir "$artifacts" --logs-dir "$qualification_logs"
```

The default runs cold stop/restart, Standby/Wake and repeated Fork, private packet wake and restore in both directions, and public volume attachment and multi-disk checkpoint/restore. For a narrower qualification, repeat `--case` with only the fixtures to run. Only successfully exercised capabilities can be published. A failed selected case does not issue a receipt. Live compute growth and Native reidentity are not certified by these cases. Do not copy receipts from a previous build. This is isolated release acceptance, not a probe of any deployed user's VM.

Stage the control-plane Composio worker with `packaging/install/package-composio.sh "$workspace" "$artifacts/composio.tar.gz"`. The offline workspace supplies Node, npm and the cache for the production npm lockfile. Run `packaging/install/selfhost/pack-selfhost-release.sh --tag "$tag" --artifacts-dir "$artifacts" --out-dir "$out"` with a fresh output directory for each tag. It checks and packages `selfhost-qualification.json` with the platform layer; a missing receipt requires the explicit development-only `--allow-unqualified` option. Publish the output as release assets. Add `--reuse-manifest "$previous_manifest"` to keep identical layers on their original release tags. Keep those assets available while a published manifest references them. Add `--monolith` to additionally include the single archive.

For the first upgrade from a pre-layered installation, verify the target release’s standalone `deepfork-deploy-linux-amd64` against its SHA-256 sidecar and run that executable with `upgrade --release-tag "$tag"`. The deployer checks the installed Worker and firmware files before downloading missing layers. Subsequent upgrades reuse verified archives under `/var/tmp/deepfork-selfhost-release/.layers/`. A control-plane install needs only the platform layer. A fresh Worker or all-in-one install also fetches the rootfs unless a system image is supplied.

Installation and upgrade activate the receipt only for the matching Bundle and shipped template. Custom templates do not inherit it. A matching receipt can be installed even when the rootfs is already imported or the runtime services are kept running. The controller (or paired Worker) also verifies the running Worker identity when reporting capabilities. The receipt is deliberately outside `RuntimeBundle/1`, so it does not change the identity of existing saved state.

## Changing the self-host RuntimeBundle/1 digest

Use the new release's `deepfork-deploy upgrade --artifacts-dir <release>` to upgrade an older installation. The target release must include the matching `platformd` and a Worker with the `upgrade-stopped-bundle` command. Cold-stop user System machines and finish or reconcile pending operations first. Resume hibernated machines with their original reader before stopping them. The handoff supports dedicated self-host Workers with local disk backings. Retained memory snapshots and backup receipts continue to identify the bundle and reader needed to restore them.

On an all-in-one host the installer stops controller admission, then retires the private golden VMs and their children through the original Serve. It saves SQLite snapshots of the configured platform registry and the Worker's `worker/catalog.sqlite` after the drain. These snapshots include committed WAL pages. A failed switch or health check restores the databases, binaries and config pins before restarting the original services. The configured pool size is retained, so either release can recreate the drained slots.

Serve registers a digest and executable hash with the Worker on its first scoped lookup. Registration alone does not transfer existing machines. Binding discovery and stopped-instance retirement check the bundle of the last execution. The offline Worker handoff records the new owner for that specific exited incarnation, moves available product volumes and lifecycle policies to the new bundle, and preserves execution and operation receipts. Cold launch reopens the existing managed disk plan and its writable volume heads. A reserved private address can move to the new launch only at the expected reservation revision, after its previous TAP has been retired and the Worker has authorized the handoff for its exited owner. The immutable `selfhost-system-root` generation and product attachment identities keep their original storage.

The controller verifies both bundle pins and the Worker, Serve and endpoint identities. One transaction updates the route revision, current cold bindings, binding references and available volumes. Artifact placements already use the stable runtime instance and content digest. During the health check the controller admits login and health reads, and warm-pool reconciliation resumes after verification. Ordinary startup still requires the registered bundle to match the configured manifest.

### Paired worker-node

1. Upgrade the control-plane software first. Pause the affected Worker’s warm profiles on the controller and wait for its private slots to retire. Cold-stop user machines and finish pending operations.
2. Upgrade the worker-node with the new deploy binary. The worker-node updates its local catalog and node config. Its registry and warm-pool targets live on the controller.
3. On the Worker, run `deepfork-deploy pair-import --pair-bundle <original-pair-bundle> --receipt <renewed-receipt>` with the existing enrollment credentials. Copy the resulting receipt to the controller and run `deepfork-deploy pair-bind --receipt <renewed-receipt>`. Renewal checks the existing endpoint, certificate pin, enrollment generation, Serve ID, and the new digest over mTLS. The controller verifies Worker readiness before releasing admission.
4. Resume the affected warm profiles on the controller.

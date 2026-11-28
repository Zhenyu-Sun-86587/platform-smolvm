# Phase 3 开发基线

平台从 `c7dfa02e0532b61d63aa8b88a19502bca34e3a5d` 进入 Phase 3。该提交的父提交 `69a42f4cbba0403f0add0f5131f12cf3ae029cc3` 已合并 Kernel CoW 平台 `a606024c7478615d4d03b100179c2a9ecb9cdf7f` 和多 Worker `1c039e3791f1c3f0a83fa4d3356cabb376f694d3`。[多 Worker 控制面](multi-node-v1.md)

| 仓库 | 来源引用 | 固定源码 |
| --- | --- | --- |
| platform-smolvm | `polish/integration` | `c7dfa02e0532b61d63aa8b88a19502bca34e3a5d` |
| smolvm | `polish/runtime-candidate` | `eace7d5918eb491c954b6c5f864d3cd06c22f156` |
| libkrun | `feat/kernel-cow-runtime` | `6aef96de632c39f81727ae664e0fda254c356209` |
| libkrunfw | `deep-runtime/main` | `4d5852a59f9c8bc75780544d0fe93b5015343a32` |
| deepfork-smolvm-archive | `linux-patches/feat/kernel-cow-runtime` | `a4f76364095f63712299dd65603130c83d17ec14` |

已逐项核对固定远端分支和本地对象。Runtime 的两个 gitlink 与表中库提交一致。归档 `platform/archive/phase2-documents-2026-11-26` 固定在 `cdea06245f6aa5af147607e97f2e12396026eecf`，供历史证据追溯。

## 迁移与产物

- 平台 1019 之后依次执行 `1020_multi_worker`、`1021_worker_placement`、`1022_worker_artifacts`、`1023_packet_wake_overlay`、`1024_worker_enrollment_ticket`、`1025_worker_journal_identity`。六份 SQL 与多 Worker 分支一致。下一项平台迁移从 1026 顺序分配，由 Main 在合入时确定文件名并注册，保证滚动合并时每个升级步骤均能执行。Worker SQLite 独立保持 schema 32 起点。
- 继续使用平台当前的本地和 Node 路由选择、固定 Worker owner、RAM profile/backend、原 operation 回执及执行代际。跨 Worker 修改 owner 由 M13 的状态机决议。StatePoint 按原 Bundle 与 reader 查找，可读性由注册信息与实际能力共同决定。
- 已有 KVM closeout 的构建源为平台 `61dea3243b9d4ce3fea0fe9bd51256586ecc84c9`、Runtime `e80e2579a6c3da2167b067573bed0677e2cd8304`、libkrun `b59c9bc832c7aec308f8f8f5095e0421921cfde1`。实验 Bundle 为 `sha256:de5366c12f9bc0a5cc3dcf6bab2bc818d0d9b226a9e98ee8673ddd1245966f91`，reader 为 `managed-acceptance:sha256:2a8e8c7ab3905a61036151479213e504e7eea8b02f17fa907d783780ed4d2d5f`。本次锁定属于源码层级。有关保存点引用的 reader 在升级时继续保留。[Bundle 合同](../../packaging/deep/bundle.md)

## 公共合同

- 设备身份用 `device_id`，机器身份用 `machine_id`。记录来源设备的调用固定该设备，离线和歧义返回明确状态。Guest 绑定由 Worker 证明当前 incarnation、execution epoch 和 binding generation，续期和 Fork/恢复/迁移后重新核验。
- 凭据元数据用 `kind`、`provider`、`account_id`、`secret_ref`、`version`、`status`、`expires_at` 表示。M03 负责 sealed store 和平台恢复材料兼容。平台 token、Guest Grant、模型、Git、Composio 及用户 Secret 各自按类型授权，公开元数据不携带明文。
- 写操作沿用 platformapi 的认证、错误包装和 Operation 回执。保持 `control_epoch`、幂等键、revision、binding generation 与已提交效果。返回未知时先查询原 operation。Session 同时提供稳定的 session/message/request ID 和事件 seq，PTY 字节继续以原流传输。
- 文件查询通过 `view=live|saved` 选择，返回 `source_kind`、`capture_id`/`view_id`、`captured_at`、`read_only`、`scope`，实时流绑定 `execution_epoch`。已保存视图固定原捕获并保持只读；M08 拥有路径、流和错误合同，M12 提供保存点 reader。
- 存储使用不可变闭包，传递 `closure_digest`、`bundle_digest`、`reader_id`、全部 `disk_generations`、`residency`、`remote_committed_at` 和 `transfer_attempt_id`。已有 Backup 和 StatePoint 内容校验继续适用。
- 网络转移传递 machine、source/target Worker、owner/execution epoch、attachment/policy revision、route domain 与 Guest 地址。M11 负责准备、发布和撤回路由，M13 决议 owner。Spec 使用 created/current、expected revision/hash 和 dry-run，实际结果区分 live、reboot、拒绝及部分失败。
- SDK 按领域暴露机器、Task/Operation、文件、存储、网络及适用产品资源。领域包提供实现和独立注册差异，使用现有 API 中间件及错误形状。托管 Session 和 Automation 的 Fork 门控只约束各自对象。普通 Guest 继续拥有 root、任意程序、外网、原始 Live Fork、标准 SSH 和 OpenSSH Include。

## 公共入口归属

| 入口 | 合并 owner |
| --- | --- |
| 平台迁移编号，`internal/registry/store.go`，`internal/platformapi/server.go` | Main |
| Guest 模板和协议聚合 | Main 指定当期 owner，领域提供独立组件 |
| CLI 总入口，profile 和 Daemon IPC | M02 |
| OpenAPI，SDK 公共导出和传输，管理 MCP | M04 |
| Web 根路由和导航 | M10 |
| 安装角色配置、发布清单和最终 Bundle pin | M14 |

任务从同一平台集成提交建立独立 worktree，以单写者维护组件分支。底层库变更先提交，再更新 Runtime gitlink；平台随后记录对应 Bundle 和能力要求。仅有环境待验时，交接可用实现及准确的待验事项。

## 验证记录

本次复核了远端 SHA、实际合并父提交、迁移注册和 SQL 内容、两个 gitlink、Worker schema 32 与历史 Bundle manifest。沿用 `69a42f4` 的 Go、mTLS 和本机双 Node 证据及 `c7dfa02` 的发行构建和只读安装预检。既有 OpenSSH 用例的关闭日志差异在清理前后均有记录。工作区证据保存在 `.build/next-stage-baseline-20261128/BASELINE.md` 和 `.build/doc-archive-20261128/summary.json`。

双物理 KVM Worker、跨主机恢复和压力、当前源码的新 Bundle KVM 验收及生产部署均待对应环境与任务验证。

# 在 Cloudflare Workers 调用 TS SDK

在 Worker 的请求处理函数内使用 `@sandbox-platform/client/browser` 的 `BrowserClient`。示例会新建一台机器，查询机器和 Exec 就绪状态，写入并回读一个文件，用 Exec 读取同一个文件，最后先停机再删除。

用已经安装的 Wrangler，在 `sdk/typescript` 运行 `npm run build`。在 `examples/cloudflare-worker/.dev.vars` 配置下面四项。平台地址填写 API 根地址，由 SDK 加上 `/v1`。

```dotenv
SANDBOX_URL=https://sandbox.example.test
SANDBOX_TOKEN=replace-with-platform-token
SANDBOX_TEMPLATE_ID=t_system
SDK_SMOKE_KEY=replace-with-a-local-test-secret
```

平台令牌需要查询运行时及建机、查询、写文件、Exec 和删除的权限。选择启用了 Exec 与 Files v2 的 Linux System 模板，Guest 里需要有 `/bin/cat`。示例按已公布的 `boot.system` 能力发现本地运行时，远端 Worker 由平台自动安置。本地 workerd 要能访问平台 API。云端部署需要可达且证书受信的 HTTPS 地址，或已配置的私网连接。在部署配置中使用 Cloudflare secret 保存两个令牌。

```sh
wrangler dev --config examples/cloudflare-worker/wrangler.toml --ip 127.0.0.1 --port 8796
curl --fail-with-body -X POST -H "Authorization: Bearer ${SDK_SMOKE_KEY}" http://127.0.0.1:8796/
```

同一个测试密钥需在运行 curl 的 shell 中可用。成功响应应包含 `bytes: 16`、`exitCode: 0`、`stdout: "worker-sdk-smoke"` 及 `deleted: true`。

失败响应会附上当前机器 ID，并分别记录业务和清理阶段。停机完成后，示例核对仍是原来的绑定，再删除并读取平台的删除记录。

示例使用短命令和小 `Blob`，避免占用大量 Worker 内存。请求与平台各有时限，长任务可提交后另行查询，文件应按两边的大小限制分块或流式处理。此入口支持基于 HTTP 的 Exec 提交、等待和输出。宿主机文件路径、Node 本地文件工具、Linux Guest vsock 需要各自的运行环境。浏览器双向终端和桌面隧道未在此 Worker 用例中验收。

[Cloudflare Fetch](https://developers.cloudflare.com/workers/runtime-apis/fetch/) · [Cloudflare Secrets](https://developers.cloudflare.com/workers/configuration/secrets/)

## 用已有的 workerd 复跑

从 `sdk/typescript` 执行下方命令。测试会用 esbuild 打包同一份 Worker，在独立的 workerd 进程中通过 loopback HTTP 运行。网络权限只开放给本地夹具。

```sh
SDK_TEST_WORKERD=/path/to/workerd WORKERD_ESBUILD=/path/to/esbuild \
  node --test test/cloudflare-worker.test.mjs
```

连接真实隔离平台时，在 shell 中设置上面的四个绑定变量，再增加 `SDK_TEST_WORKERD_LIVE=1`。连接私网平台时用 `SDK_TEST_WORKERD_PLATFORM_CIDR` 传入允许的地址范围，例如目标单 IP 的 `/32`。使用私有 CA 时用 `SDK_TEST_WORKERD_PLATFORM_CA` 指定 PEM 文件，平台 URL 需与证书名称匹配。

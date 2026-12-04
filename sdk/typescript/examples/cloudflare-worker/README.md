# 在 Cloudflare Workers 调用 TS SDK

在 Worker 的请求处理函数内使用 `@sandbox-platform/client/browser` 的 `BrowserClient`。示例会新建一台机器，查询机器和 Exec 就绪状态，写入并回读一个文件，用 Exec 读取同一个文件，最后先停机再删除。

用已经安装的 Wrangler，在 `sdk/typescript` 运行 `npm run build`。在 `examples/cloudflare-worker/.dev.vars` 配置下面四项。平台地址填写 API 根地址，由 SDK 加上 `/v1`。

```dotenv
SANDBOX_URL=https://sandbox.example.test
SANDBOX_TOKEN=replace-with-platform-token
SANDBOX_TEMPLATE_ID=t_system
SDK_SMOKE_KEY=replace-with-a-local-test-secret
```

平台令牌需要建机、查询、写文件、Exec 和删除的权限。选择启用了 Exec 与 Files v2 的 Linux 系统模板，Guest 里需要有 `/bin/cat`。本地 workerd 要能访问平台 API。云端部署需要可达且证书受信的 HTTPS 地址，或已配置的私网连接。在部署配置中使用 Cloudflare secret 保存两个令牌。

```sh
wrangler dev --config examples/cloudflare-worker/wrangler.toml --ip 127.0.0.1 --port 8796
curl --fail-with-body -X POST -H "Authorization: Bearer ${SDK_SMOKE_KEY}" http://127.0.0.1:8796/
```

同一个测试密钥需在运行 curl 的 shell 中可用。成功响应应包含 `bytes: 16`、`exitCode: 0`、`stdout: "worker-sdk-smoke"` 及 `deleted: true`。

示例使用短命令和小 `Blob`，避免占用大量 Worker 内存。请求与平台各有时限，长任务可提交后另行查询，文件应按两边的大小限制分块或流式处理。此入口支持基于 HTTP 的 Exec 提交、等待和输出。宿主机文件路径、Node 本地文件工具、Linux Guest vsock 需要各自的运行环境。浏览器双向终端和桌面隧道未在此 Worker 用例中验收。

[Cloudflare Fetch](https://developers.cloudflare.com/workers/runtime-apis/fetch/) · [Cloudflare Secrets](https://developers.cloudflare.com/workers/configuration/secrets/)

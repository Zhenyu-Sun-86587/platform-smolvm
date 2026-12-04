---
name: sandboxctl-automation
description: 从当前沙箱启动 TypeScript 自动化和查看后台 Job。
---

先运行 `sandboxctl guest identity`，确认 `actions` 里有 `automation.run`。这项授权由机器所有者开启，范围是当前机器。运行入口需要装有沙箱自动化工具的镜像。

普通脚本可以用本地相对路径导入其它文件。入口文件用绝对路径，后缀是 `.run.ts`。把命令参数放在 `--` 后面。

```sh
sandboxctl guest run /绝对路径/once.run.ts -- 参数
```

命令会输出脚本的标准输出和标准错误，并传回脚本退出码。

脚本通过 `@sandbox-platform/automation` 的 `every()` 注册定时任务，或通过 `on()` 注册已授权的事件监听。用相同的启动命令提交。命令返回 Job ID 后，可以退出终端再查状态。

```sh
sandboxctl guest run /绝对路径/scheduled.run.ts
sandboxctl guest run status JOB_ID
sandboxctl guest run logs JOB_ID --follow
sandboxctl guest run stop JOB_ID
sandboxctl guest run remove JOB_ID
```

提交后连接断开时，可用 `sandboxctl guest run receipt RUN_ID` 查询。如果只保存了提交时的请求 ID，把它传给 `sandboxctl guest run receipt REQUEST_ID --request`。收到权限错误时先确认当前身份和授权。

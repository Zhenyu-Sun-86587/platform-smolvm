---
name: sandboxctl-desktop
description: 操作与远程桌面共享的常驻浏览器，或在 Guest 运行独立 Playwright。
---

带浏览器工具的桌面镜像支持以下命令。浏览器在沙箱的远程桌面中打开。人可以同时看同一个窗口。关闭再打开时保留浏览器配置和已保存的登录。

```sh
sandbox-browser open https://example.com/
sandbox-browser fill "字段标签" "内容"
sandbox-browser click "按钮文字"
sandbox-browser status
sandbox-browser close
```

`fill` 按表单标签定位，`click` 按页面上的文字定位。两者都要求匹配唯一元素。要查看动作后的页面，先查 `status`，也可以从远程桌面直接观察。常驻浏览器由沙箱桌面用户运行，默认的机器管理用户可以从 Guest 发出这些命令。

自动化测试可从独立的 Playwright 实例开始。从桌面终端运行时可以打开有界面的实例。

```js
const { chromium } = await import(process.env.PLAYWRIGHT_CORE)
const browser = await chromium.launch({ channel: "chromium", headless: !process.env.DISPLAY })
try {
  const page = await browser.newPage()
  await page.goto("https://example.com/")
  console.log(await page.title())
} finally {
  await browser.close()
}
```

保存为 `example.mjs`，执行 `sandbox-playwright ./example.mjs`。脚本可以用标准 Playwright 的 `getByRole`、`getByLabel` 和下载事件继续操作。

import type { Machine } from "../../sdk/typescript/src/index"
import { machine as machinePath } from "../../sdk/typescript/src/index"
import type { Actions } from "./main"
import { t } from "./i18n"

const shellScript = [
  'export TERM=xterm-256color HOME=/root LANG=C.UTF-8',
  'cd /root 2>/dev/null || true',
  'HOST_LABEL="${SANDBOX_HOST:-$(hostname 2>/dev/null || echo sandbox)}"',
  'if [ -x /bin/bash ]; then',
  '  export PS1="\\[\\033[1;32m\\]\\u@${HOST_LABEL}\\[\\033[0m\\]:\\[\\033[1;34m\\]\\w\\[\\033[0m\\]\\$ "',
  '  exec /bin/bash --norc -i',
  'fi',
  'export HOST_LABEL PS1=\'root@$HOST_LABEL:$PWD# \'',
  'if command -v busybox >/dev/null && busybox ash -c \':\' 2>/dev/null; then',
  '  exec busybox ash -i',
  'fi',
  'if command -v rlwrap >/dev/null; then',
  '  exec rlwrap /bin/sh -i',
  'fi',
  'if (/bin/sh -o emacs -c \':\') 2>/dev/null; then',
  '  exec /bin/sh -o emacs -i',
  'fi',
  'exec /bin/sh -i',
].join("\n")

export async function openInteractiveShell(machine: Machine, actions: Actions) {
  const safeHost = (machine.name || "sandbox").replace(/[^a-zA-Z0-9._-]/g, "-") || "sandbox"
  // The exec endpoint holds the binding and wakes the guest before dispatch.
  const session = await actions.mutate<{ exec_id: string }>(machinePath(machine.machine_id) + "/execs", {
    argv: ["/bin/sh", "-c", shellScript], cwd: "/root", user: "root",
    env: { TERM: "xterm-256color", HOME: "/root", LANG: "C.UTF-8", SANDBOX_HOST: safeHost },
    tty: true, interactive: true, cols: 120, rows: 36,
  }, { revision: machine.revision })
  if (!session?.exec_id) throw new Error(t("Missing terminal session ID.", "终端未返回会话 ID。"))
  return session.exec_id
}

import type { Machine } from "../../sdk/typescript/src/index"
import { machine as machinePath } from "../../sdk/typescript/src/index"
import type { Actions } from "./main"
import { t } from "./i18n"

const shellScript = [
  'export TERM=xterm-256color LANG=C.UTF-8',
  'HOST_LABEL="${SANDBOX_HOST:-$(hostname 2>/dev/null || echo sandbox)}"',
  'mkdir -p /workspace 2>/dev/null || true',
  'if [ "$(id -u)" = "0" ]; then',
  '  if ! id -u sandbox >/dev/null 2>&1 && command -v useradd >/dev/null 2>&1; then',
  '    useradd --create-home --user-group --shell /bin/bash sandbox 2>/dev/null || useradd --create-home --shell /bin/bash sandbox 2>/dev/null || true',
  '  fi',
  '  if id -u sandbox >/dev/null 2>&1; then',
  '    mkdir -p /home/sandbox /home/sandbox/.cache /workspace 2>/dev/null || true',
  '    chown sandbox:sandbox /home/sandbox /home/sandbox/.cache /workspace 2>/dev/null || chown sandbox /home/sandbox /home/sandbox/.cache /workspace 2>/dev/null || true',
  '    if [ -d /etc/sudoers.d ] && [ ! -f /etc/sudoers.d/sandbox ]; then',
  '      printf "sandbox ALL=(ALL) NOPASSWD:ALL\\n" > /etc/sudoers.d/sandbox 2>/dev/null && chmod 0440 /etc/sudoers.d/sandbox 2>/dev/null || true',
  '    fi',
  '    SANDBOX_UID=$(id -u sandbox)',
  '    SANDBOX_GID=$(id -g sandbox)',
  '    export HOME=/home/sandbox USER=sandbox LOGNAME=sandbox',
  '    cd /workspace 2>/dev/null || cd /home/sandbox 2>/dev/null || true',
  '    if [ -x /bin/bash ]; then',
  '      export PS1="\\[\\033[1;32m\\]\\u@${HOST_LABEL}\\[\\033[0m\\]:\\[\\033[1;34m\\]\\w\\[\\033[0m\\]\\\\$ "',
  '      if command -v setpriv >/dev/null 2>&1; then',
  '        exec setpriv --reuid="$SANDBOX_UID" --regid="$SANDBOX_GID" --init-groups /bin/bash --norc -i',
  '      elif command -v runuser >/dev/null 2>&1; then',
  '        exec runuser -u sandbox -- /bin/bash --norc -i',
  '      elif command -v su >/dev/null 2>&1; then',
  '        exec su -m -s /bin/bash sandbox',
  '      fi',
  '    fi',
  '  fi',
  'fi',
  'cd /workspace 2>/dev/null || cd "${HOME:-/}" 2>/dev/null || true',
  'if [ -x /bin/bash ]; then',
  '  export PS1="\\[\\033[1;32m\\]\\u@${HOST_LABEL}\\[\\033[0m\\]:\\[\\033[1;34m\\]\\w\\[\\033[0m\\]\\\\$ "',
  '  exec /bin/bash --norc -i',
  'fi',
  'export HOST_LABEL PS1=\'${USER:-sandbox}@$HOST_LABEL:$PWD$ \'',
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
  // Bootstrap ensures the Boxd-style non-root `sandbox` user & `/workspace` exist, then drops privileges cleanly.
  const session = await actions.mutate<{ exec_id: string }>(machinePath(machine.machine_id) + "/execs", {
    argv: ["/bin/sh", "-c", shellScript], cwd: "/workspace", user: "root",
    env: { TERM: "xterm-256color", LANG: "C.UTF-8", SANDBOX_HOST: safeHost },
    tty: true, interactive: true, cols: 120, rows: 36,
  }, { revision: machine.revision })
  if (!session?.exec_id) throw new Error(t("Missing terminal session ID.", "终端未返回会话 ID。"))
  return session.exec_id
}

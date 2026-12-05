import type { Machine } from "../../sdk/typescript/src/index"
import { machine as machinePath } from "../../sdk/typescript/src/index"
import { guestHome, guestWorkspace } from "./guest-workspace"
import type { Actions } from "./main"
import { t } from "./i18n"

const guestEnvironment = String.raw`set -eu
export HOME=${guestHome}
SHELL=/bin/bash
if [ ! -x "$SHELL" ]; then SHELL=/bin/sh; fi
export SHELL`

const provisionWorkspace = String.raw`if ! id -u pock >/dev/null 2>&1; then
  if command -v useradd >/dev/null; then
    if getent group pock >/dev/null; then
      useradd -m -d "$HOME" -g pock -s "$SHELL" pock
    else
      useradd -m -d "$HOME" -U -s "$SHELL" pock
    fi
  else
    adduser -D -h "$HOME" -s "$SHELL" pock
  fi || id -u pock >/dev/null
elif command -v usermod >/dev/null; then
  account=$(getent passwd pock)
  if [ "$(echo "$account" | cut -d: -f6)" != "$HOME" ]; then usermod -d "$HOME" pock; fi
  if [ "$(echo "$account" | cut -d: -f7)" != "$SHELL" ]; then usermod -s "$SHELL" pock; fi
fi

if ! grep -q '^pock:' /etc/group; then
  if command -v groupadd >/dev/null; then groupadd -f pock; else addgroup pock; fi
fi
mkdir -p "$HOME/.cache" "${guestWorkspace}"
chown -h pock:pock "$HOME" "$HOME/.cache" "${guestWorkspace}"
rmdir /workspace 2>/dev/null || true

desktop_home=/home/sandbox-desktop
if [ -d "$desktop_home" ]; then
  if ! desktop_uid=$(id -u sandbox-desktop 2>/dev/null); then
    rm -rf -- "$desktop_home"
  elif pgrep -u "$desktop_uid" >/dev/null 2>&1; then
    : # A running desktop still uses its current home.
  elif [ "$?" -eq 1 ]; then
    if [ "$(getent passwd sandbox-desktop | cut -d: -f6)" != "$desktop_home" ]; then
      rm -rf -- "$desktop_home"
    elif [ -x /usr/local/libexec/sandbox-desktop ]; then
      # The desktop service needs this account for future sessions.
      usermod -m -d /var/lib/sandbox-desktop sandbox-desktop
    else
      userdel -r sandbox-desktop
    fi
  fi
fi

if [ -d /etc/sudoers.d ] && [ ! -e /etc/sudoers.d/pock ]; then
  printf 'pock ALL=(ALL) NOPASSWD:ALL\n' > /etc/sudoers.d/pock && chmod 0440 /etc/sudoers.d/pock
fi`

const enterWorkspace = String.raw`export USER=pock LOGNAME=pock
cd "${guestWorkspace}"`

const interactiveBash = String.raw`if [ "$SHELL" = /bin/bash ]; then
  export PS1='\[\033[1;32m\]\u@'"$SANDBOX_HOST"'\[\033[0m\]:\[\033[1;34m\]\w\[\033[0m\]\$ '
  set -- /bin/bash --norc -i
else
  export PS1='\u@'"$SANDBOX_HOST"':\w\$ '
  set -- /bin/sh -i
fi`

const execAsPock = String.raw`uid=$(id -u pock)
gid=$(id -g pock)
[ "$uid" -ne 0 ]
if command -v setpriv >/dev/null; then exec setpriv --reuid="$uid" --regid="$gid" --init-groups -- "$@"; fi
if command -v runuser >/dev/null; then exec runuser -u pock -- "$@"; fi
exec su -m -s /bin/sh -c 'exec "$@"' pock sh "$@"`

// The saved argv is passed as positional parameters and runs only after switching users.
export function guestWorkspaceCommand(argv: string[]) {
  const script = [
    guestEnvironment,
    `if [ ! -d "${guestWorkspace}" ] || [ "$(stat -c %U:%G "${guestWorkspace}")" != pock:pock ]; then`,
    provisionWorkspace,
    "fi",
    enterWorkspace,
    execAsPock,
  ].join("\n")
  return { argv: ["/bin/sh", "-c", script, "sandbox-workspace", ...argv], cwd: "/", user: "root" }
}

export async function openInteractiveShell(machine: Machine, actions: Actions) {
  const safeHost = (machine.name || "pock").replace(/[^a-zA-Z0-9._-]/g, "-") || "pock"
  const shellScript = [guestEnvironment, provisionWorkspace, enterWorkspace, interactiveBash, execAsPock].join("\n")
  // Bootstrap from an existing directory so fresh guests can create their workspace.
  const session = await actions.mutate<{ exec_id: string }>(machinePath(machine.machine_id) + "/execs", {
    argv: ["/bin/sh", "-c", shellScript], cwd: "/", user: "root",
    env: { TERM: "xterm-256color", LANG: "C.UTF-8", SANDBOX_HOST: safeHost },
    tty: true, interactive: true, cols: 120, rows: 36,
  }, { revision: machine.revision })
  if (!session?.exec_id) throw new Error(t("Missing terminal session ID.", "终端未返回会话 ID。"))
  return session.exec_id
}

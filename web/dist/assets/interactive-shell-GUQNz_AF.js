import{G as u,H as f,t as k}from"./console.module-C4vgk_AH.js";const h="pock",n="/home/"+h,s=n+"/workspace";async function $(e){for(const t of[s,n])try{return{path:t,page:await e(t)}}catch(o){if(!(o instanceof u)||o.code!=="NOT_FOUND"&&o.code!=="GUEST_LIST_FAILED")throw o}return{path:"/",page:await e("/")}}const c=String.raw`set -eu
export HOME=${n}
SHELL=/bin/bash
if [ ! -x "$SHELL" ]; then SHELL=/bin/sh; fi
export SHELL`,i=String.raw`if ! id -u pock >/dev/null 2>&1; then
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
mkdir -p "$HOME/.cache" "${s}"
chown -h pock:pock "$HOME" "$HOME/.cache" "${s}"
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
fi`,d=String.raw`export USER=pock LOGNAME=pock
cd "${s}"`,l=String.raw`if [ "$SHELL" = /bin/bash ]; then
  export PS1='\[\033[1;32m\]\u@'"$SANDBOX_HOST"'\[\033[0m\]:\[\033[1;34m\]\w\[\033[0m\]\$ '
  set -- /bin/bash --norc -i
else
  export PS1='\u@'"$SANDBOX_HOST"':\w\$ '
  set -- /bin/sh -i
fi`,p=String.raw`uid=$(id -u pock)
gid=$(id -g pock)
[ "$uid" -ne 0 ]
if command -v setpriv >/dev/null; then exec setpriv --reuid="$uid" --regid="$gid" --init-groups -- "$@"; fi
if command -v runuser >/dev/null; then exec runuser -u pock -- "$@"; fi
exec su -m -s /bin/sh -c 'exec "$@"' pock sh "$@"`;function g(e){return{argv:["/bin/sh","-c",[c,`if [ ! -d "${s}" ] || [ "$(stat -c %U:%G "${s}")" != pock:pock ]; then`,i,"fi",d,p].join(`
`),"sandbox-workspace",...e],cwd:"/",user:"root"}}async function v(e,t){const o=(e.name||"pock").replace(/[^a-zA-Z0-9._-]/g,"-")||"pock",a=[c,i,d,l,p].join(`
`),r=await t.mutate(f(e.machine_id)+"/execs",{argv:["/bin/sh","-c",a],cwd:"/",user:"root",env:{TERM:"xterm-256color",LANG:"C.UTF-8",SANDBOX_HOST:o},tty:!0,interactive:!0,cols:120,rows:36},{revision:e.revision});if(!r?.exec_id)throw new Error(k("Missing terminal session ID.","终端未返回会话 ID。"));return r.exec_id}export{h as a,g as b,s as g,$ as l,v as o};

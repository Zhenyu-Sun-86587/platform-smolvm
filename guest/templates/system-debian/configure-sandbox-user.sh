#!/bin/sh
# Run inside the prepared Debian root with chroot and /bin/sh -s.
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

action=${1-}
case "$#:$action" in
    0:|1:--desktop|1:--check) ;;
    *) fail "usage: configure-sandbox-user.sh [--desktop|--check]" ;;
esac
[ "$(id -u)" = 0 ] && grep -qx 'ID=debian' /etc/os-release ||
    fail "run inside the prepared Debian guest as root"

# Refuse unexpected homes so an existing user's data is never discarded.
directory_or_absent() {
    [ ! -L "$1" ] && { [ ! -e "$1" ] || [ -d "$1" ]; } ||
        fail "expected a directory at $1"
}

desktop_home=/var/lib/sandbox-desktop
legacy_home=/home/sandbox-desktop
legacy_login_home=/home/sandbox
pock_home=/home/pock
home_workspace=$pock_home/workspace
workspace_link=home/pock/workspace
sudoers=/etc/sudoers.d/pock
rule_text='pock ALL=(ALL:ALL) NOPASSWD: ALL'
directory_or_absent /home
directory_or_absent /etc/sudoers.d
for entry in /home/* /home/.[!.]* /home/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    case "$entry" in
        "$pock_home"|"$legacy_login_home"|"$legacy_home"|/home/dev) directory_or_absent "$entry" ;;
        *) fail "unexpected home entry $entry; preserve or migrate it first" ;;
    esac
done

# System Agent desktop-drop ownership and the VNC wrappers use this exact
# account name. Preserve its numeric IDs and keep the graphical session non-login.
directory_or_absent "$desktop_home"
desktop_required=no
if [ "$action" = --desktop ] || [ -e /etc/systemd/system/sandbox-desktop.service ] ||
    [ -e /usr/local/libexec/sandbox-desktop-start ]; then
    desktop_required=yes
fi

if [ "$action" = --check ]; then
    # Used on a read-only, unbooted image, including before /proc is mounted.
    [ -e /etc/hosts ] || [ -L /etc/hosts ] || exit 1
    pock_entry=$(getent passwd pock) || exit 1
    [ "$(printf '%s\n' "$pock_entry" | cut -d: -f6,7)" = "$pock_home:/bin/bash" ] || exit 1
    uid=$(id -u pock)
    gid=$(id -g pock)
    [ "$uid" != 0 ] && [ "$gid" != 0 ] || exit 1
    for dir in "$pock_home" "$pock_home/.cache" "$home_workspace"; do
        [ ! -L "$dir" ] && [ -d "$dir" ] && [ "$(stat -c '%u:%g' "$dir")" = "$uid:$gid" ] || exit 1
    done
    [ "$(readlink /workspace)" = "$workspace_link" ] && [ ! -e "$legacy_home" ] && [ ! -e "$legacy_login_home" ] || exit 1
    if entry=$(getent passwd sandbox-desktop); then
        [ "$(printf '%s\n' "$entry" | cut -d: -f6,7)" = "$desktop_home:/usr/sbin/nologin" ] || exit 1
        uid=$(id -u sandbox-desktop)
        gid=$(id -g sandbox-desktop)
        [ "$uid" != 0 ] && [ "$gid" != 0 ] && [ -d "$desktop_home" ] &&
            [ "$(stat -c '%u:%g' "$desktop_home")" = "$uid:$gid" ] || exit 1
    elif [ "$desktop_required" = yes ] || [ -e "$desktop_home" ]; then
        exit 1
    fi
    [ ! -L "$sudoers" ] && [ -f "$sudoers" ] && [ "$(stat -c '%u:%g:%a' "$sudoers")" = 0:0:440 ] || exit 1
    printf '%s\n' "$rule_text" | cmp -s - "$sudoers"
    exit
fi

# Minimal System images can omit /etc/hosts. Resolve the guest's own
# hostname locally so sudo works even before DNS is configured.
if [ ! -e /etc/hosts ] && [ ! -L /etc/hosts ]; then
    printf '127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost\n' >/etc/hosts
    guest_name=$(head -n 1 /etc/hostname 2>/dev/null || true)
    case "$guest_name" in
        ''|localhost|*[!A-Za-z0-9.-]*) ;;
        *) printf '127.0.1.1\t%s\n' "$guest_name" >>/etc/hosts ;;
    esac
    chmod 0644 /etc/hosts
fi

if desktop_entry=$(getent passwd sandbox-desktop); then
    [ "$(id -u sandbox-desktop)" != 0 ] && [ "$(id -g sandbox-desktop)" != 0 ] ||
        fail "sandbox-desktop requires a non-root UID and GID"
    case "$(printf '%s\n' "$desktop_entry" | cut -d: -f6)" in
        "$legacy_home")
            [ ! -e "$desktop_home" ] || fail "desktop migration destination already exists"
            usermod --home "$desktop_home" --move-home sandbox-desktop
            ;;
        "$desktop_home") [ ! -e "$legacy_home" ] || fail "both desktop homes exist" ;;
        *) fail "unexpected home for sandbox-desktop" ;;
    esac
    if [ ! -d "$desktop_home" ]; then
        install -d -m 0750 -o sandbox-desktop -g "$(id -g sandbox-desktop)" "$desktop_home"
    fi
    chown sandbox-desktop:"$(id -g sandbox-desktop)" "$desktop_home"
    if [ "$(printf '%s\n' "$desktop_entry" | cut -d: -f7)" != /usr/sbin/nologin ]; then
        usermod --shell /usr/sbin/nologin sandbox-desktop
    fi
elif [ -e "$legacy_home" ] || [ -e "$desktop_home" ]; then
    fail "desktop data exists without its account"
elif [ "$desktop_required" = yes ]; then
    useradd --system --create-home --user-group --home-dir "$desktop_home" \
        --shell /usr/sbin/nologin sandbox-desktop
fi

if saved_account=$(getent passwd sandbox); then
    [ "$(printf '%s\n' "$saved_account" | cut -d: -f6)" = "$legacy_login_home" ] &&
        [ "$(id -u sandbox)" != 0 ] && [ "$(id -gn sandbox)" = sandbox ] && [ "$(id -g sandbox)" != 0 ] &&
        [ ! -e "$pock_home" ] && ! getent passwd pock >/dev/null && ! getent group pock >/dev/null ||
        fail "cannot rename the login account in this image"
    groupmod -n pock sandbox
    usermod --login pock --home "$pock_home" --move-home sandbox
    rm -f -- /etc/sudoers.d/sandbox
elif [ -e "$legacy_login_home" ]; then
    fail "login data exists without its account"
fi

if pock_entry=$(getent passwd pock); then
    [ "$(printf '%s\n' "$pock_entry" | cut -d: -f6)" = "$pock_home" ] ||
        fail "unexpected home for pock"
    [ "$(id -u pock)" != 0 ] && [ "$(id -g pock)" != 0 ] ||
        fail "pock requires a non-root UID and GID"
    if [ "$(printf '%s\n' "$pock_entry" | cut -d: -f7)" != /bin/bash ]; then
        usermod --shell /bin/bash pock
    fi
else
    set -- --create-home --home-dir "$pock_home" --shell /bin/bash
    if group_entry=$(getent group pock); then
        [ "$(printf '%s\n' "$group_entry" | cut -d: -f3)" != 0 ] || fail "pock group has GID 0"
        set -- "$@" --gid pock
    else
        set -- "$@" --user-group
    fi
    if ! getent passwd 1000 >/dev/null; then set -- "$@" --uid 1000; fi
    useradd "$@" pock
fi
gid=$(id -g pock)
directory_or_absent "$pock_home/.cache"
mkdir -p -m 0700 -- "$pock_home" "$pock_home/.cache"
chown pock:"$gid" "$pock_home" "$pock_home/.cache"

# Saved views and the shell both use the physical home workspace. Keep a
# relative alias for callers that still use the older /workspace path.
if [ -L "$home_workspace" ]; then
    [ ! -L /workspace ] && [ -d /workspace ] && [ "$(readlink -f "$home_workspace")" = /workspace ] ||
        fail "unexpected symlink at $home_workspace"
    rm -- "$home_workspace"
fi
directory_or_absent "$home_workspace"
if [ -L /workspace ]; then
    case "$(readlink /workspace)" in
        "$workspace_link"|"$home_workspace"|home/sandbox/workspace|/home/sandbox/workspace) ;;
        *) fail "/workspace points to an unexpected destination" ;;
    esac
elif [ -d /workspace ] && [ ! -d "$home_workspace" ]; then
    mv -T -- /workspace "$home_workspace"
elif [ -d /workspace ]; then
    # Preserve existing work in both locations, including dotfiles. Check all
    # names before moving the first item so collisions leave both trees intact.
    set -- /workspace/* /workspace/.[!.]* /workspace/..?*
    for item do
        [ -e "$item" ] || [ -L "$item" ] || continue
        target=$home_workspace/${item##*/}
        [ ! -e "$target" ] && [ ! -L "$target" ] || fail "conflicting workspace entry $target"
    done
    for item do
        [ -e "$item" ] || [ -L "$item" ] || continue
        mv -T -- "$item" "$home_workspace/${item##*/}"
    done
    rmdir /workspace
elif [ -e /workspace ]; then
    fail "expected a directory at /workspace"
fi
mkdir -p -- "$home_workspace"
chown pock:"$gid" "$home_workspace"
ln -sfnT -- "$workspace_link" /workspace

mkdir -p /etc/sudoers.d
rule=$(mktemp /etc/sudoers.d/.pock.XXXXXXXX)
trap 'rm -f -- "$rule"' EXIT
printf '%s\n' "$rule_text" >"$rule"
chmod 0440 "$rule"
if command -v visudo >/dev/null 2>&1; then visudo -cf "$rule" >/dev/null; fi
if [ -L "$sudoers" ] || [ ! -f "$sudoers" ] ||
    [ "$(stat -c '%u:%g:%a' "$sudoers")" != 0:0:440 ] || ! cmp -s "$rule" "$sudoers"; then
    mv -T -- "$rule" "$sudoers"
fi

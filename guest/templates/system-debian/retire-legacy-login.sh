#!/bin/sh
(
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
rule=/etc/sudoers.d/90-sandbox-dev
config=/etc/ssh/sandbox-managed/sshd_config

old_config() { [ -f "$config" ] && [ ! -L "$config" ] && grep -Eq '^AllowUsers (pock )?dev root$' "$config"; }
legacy_rule() { [ ! -L "$rule" ] && [ -f "$rule" ] && [ "$(cat "$rule")" = 'dev ALL=(ALL) NOPASSWD:ALL' ]; }
legacy_dev_account() {
    entry=$(getent passwd dev 2>/dev/null) || return 1
    [ "$(id -u dev 2>/dev/null || :)" = 1002 ] && [ "$(id -g dev 2>/dev/null || :)" = 1002 ] || return 1
    home=$(printf '%s\n' "$entry" | cut -d: -f6)
    shell=$(printf '%s\n' "$entry" | cut -d: -f7)
    [ "$home" = /home/dev ] || return 1
    [ "$shell" = /usr/sbin/nologin ] || legacy_rule
}
legacy_dev_home() {
    [ ! -L /home/dev ] && [ -d /home/dev ] && [ "$(stat -c '%u:%g' /home/dev)" = 1002:1002 ]
}
legacy_dev_group() {
    grp=$(getent group dev 2>/dev/null) || return 1
    [ "$(printf '%s\n' "$grp" | cut -d: -f3)" = 1002 ]
}
needs_work() {
    [ -f "$rule" ] || old_config || legacy_dev_account || legacy_dev_home || legacy_dev_group
}

needs_work || exit 0
[ "${1-}" != --check ] || exit 1
exec 9</etc
flock -x 9

# Remove the retired product dev account (UID/GID 1002) and /home/dev.
# Never touch an independently created account with a different UID/GID.
if legacy_dev_account; then
    if [ ! -d /proc/1 ] || ! pgrep -u 1002 >/dev/null 2>&1; then
        userdel --force dev 2>/dev/null || userdel dev
    else
        usermod --expiredate 1 --lock --shell /usr/sbin/nologin dev
    fi
fi
if legacy_rule; then
    rm -f -- "$rule"
fi
if ! getent passwd dev >/dev/null 2>&1; then
    if legacy_dev_group; then
        groupdel dev 2>/dev/null || true
    fi
    if legacy_dev_home; then
        rm -rf -- /home/dev
    fi
fi
if old_config; then
    tmp=$(mktemp "${config%/*}/.sshd-config.XXXXXX")
    trap 'rm -f -- "$tmp"' 0
    sed -E 's/^AllowUsers (pock )?dev root$/AllowUsers pock root/' "$config" >"$tmp"
    chmod --reference="$config" "$tmp"
    mv -fT -- "$tmp" "$config"
    if [ -d /run/systemd/system ] && systemctl is-active --quiet sandbox-managed-sshd.service; then
        # HUP rereads configuration without terminating current sessions.
        systemctl kill --kill-who=main --signal=HUP sandbox-managed-sshd.service
    fi
fi
)

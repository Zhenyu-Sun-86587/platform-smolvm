#!/bin/sh
(
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
rule=/etc/sudoers.d/90-sandbox-dev
config=/etc/ssh/sandbox-managed/sshd_config
old_config() { [ -f "$config" ] && [ ! -L "$config" ] && grep -Eq '^AllowUsers (pock )?dev root$' "$config"; }
[ -f "$rule" ] || old_config || exit 0
[ "${1-}" != --check ] || exit 1
exec 9</etc
flock -x 9

# Only retire the former product account. Preserve its UID, home and data,
# and don't touch an independently created account with the same name.
if [ ! -L "$rule" ] && [ -f "$rule" ] &&
    [ "$(cat "$rule")" = 'dev ALL=(ALL) NOPASSWD:ALL' ] &&
    [ "$(id -u dev 2>/dev/null || :)" = 1002 ] && [ "$(id -g dev)" = 1002 ]; then
    usermod --expiredate 1 --lock --shell /usr/sbin/nologin dev
    rm -f -- "$rule"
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

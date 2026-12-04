#!/bin/sh
(
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
rule=/etc/sudoers.d/90-sandbox-dev
policy='dev ALL=(ALL) NOPASSWD:ALL'

account_ready() {
    case "$(LC_ALL=C id dev 2>/dev/null)" in
        'uid=1002(dev) gid=1002(dev) groups='*'(sudo)'*) return 0 ;;
        *) return 1 ;;
    esac
}
ready() {
    [ -d /home/dev ] && [ ! -L /home/dev ] &&
        [ -d /home/dev/workspace ] && [ ! -L /home/dev/workspace ] &&
        [ ! -L /etc/sudoers.d ] && [ -f "$rule" ] && [ ! -L "$rule" ] || return 1
    # One numeric stat for all three paths. No NSS lookups for file owners.
    set -- $(stat -c '%u:%g:%a' /home/dev /home/dev/workspace "$rule")
    [ "$#" = 3 ] && [ "${1%:*}" = 1002:1002 ] && [ "${2%:*}" = 1002:1002 ] &&
        [ "$3" = 0:0:440 ] && account_ready &&
        { IFS= read -r line && [ "$line" = "$policy" ] && ! IFS= read -r line && [ -z "$line" ]; } <"$rule"
}
if ready; then exit 0; fi
[ "${1-}" != --check ] || exit 1

# A first login can coincide with boot provisioning or another SSH session.
exec 9</etc
flock -x 9
if ready; then exit 0; fi
[ ! -L /home/dev ] && [ ! -L /home/dev/workspace ] && [ ! -L /etc/sudoers.d ] || exit 1
uid=$(id -u dev 2>/dev/null) || uid=
[ "$uid" != 0 ] || exit 1
if [ "$uid" != 1002 ] && getent passwd 1002 >/dev/null; then exit 1; fi
getent group sudo >/dev/null || groupadd --system sudo
if group=$(getent group dev); then
    gid=${group%:*}
    gid=${gid##*:}
    [ "$gid" != 0 ] || exit 1
    [ "$gid" = 1002 ] || groupmod -g 1002 dev
else
    groupadd -g 1002 dev
fi
if [ -n "$uid" ]; then
    account_ready || usermod -u 1002 -g dev -a -G sudo dev
else
    # An impossible password hash permits key login without an empty password.
    useradd -m -u 1002 -g dev -s /bin/bash -G sudo -p '*' dev
fi
if [ ! -d /home/dev ]; then mkdir -m 0750 /home/dev; fi
if [ ! -d /home/dev/workspace ]; then mkdir -m 0755 /home/dev/workspace; fi
chown -h dev:dev /home/dev /home/dev/workspace
install -d -m 0755 /etc/sudoers.d
tmp=$(mktemp /etc/sudoers.d/.sandbox-dev.XXXXXX)
trap 'rm -f -- "$tmp"' 0
printf '%s\n' "$policy" >"$tmp"
chmod 0440 "$tmp"
mv -fT -- "$tmp" "$rule"
)

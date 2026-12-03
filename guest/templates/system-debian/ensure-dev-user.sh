#!/bin/sh
(
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
rule=/etc/sudoers.d/90-sandbox-dev
policy='dev ALL=(ALL) NOPASSWD:ALL'

in_sudo_group() {
    case " $(id -Gn dev) " in
        *' sudo '*) return 0 ;;
        *) return 1 ;;
    esac
}
ready() {
    [ -d /home/dev ] && [ ! -L /home/dev ] && [ -f "$rule" ] && [ ! -L "$rule" ] &&
        owner=$(stat -c '%u:%U:%G' /home/dev) && [ "${owner#*:}" = dev:dev ] &&
        [ "${owner%%:*}" != 0 ] && in_sudo_group &&
        [ "$(stat -c '%u:%g:%a' "$rule")" = 0:0:440 ] &&
        { IFS= read -r line && [ "$line" = "$policy" ] && ! IFS= read -r line && [ -z "$line" ]; } <"$rule"
}
if ready; then exit 0; fi
[ "${1-}" != --check ] || exit 1

# A first login can coincide with boot provisioning or another SSH session.
exec 9</etc
flock -x 9
if ready; then exit 0; fi
[ ! -L /home/dev ] && [ ! -L /etc/sudoers.d ] || exit 1
getent group sudo >/dev/null || groupadd --system sudo
if uid=$(id -u dev 2>/dev/null); then
    [ "$uid" != 0 ] || exit 1
    in_sudo_group || usermod -a -G sudo dev
else
    # An impossible password hash permits key login without an empty password.
    if getent group dev >/dev/null; then set -- -g dev; else set -- -U; fi
    useradd -m "$@" -s /bin/bash -G sudo -p '*' dev
fi
getent group dev >/dev/null || groupadd dev
if [ ! -d /home/dev ]; then mkdir -m 0750 /home/dev; fi
chown -h dev:dev /home/dev
install -d -m 0755 /etc/sudoers.d
tmp=$(mktemp /etc/sudoers.d/.sandbox-dev.XXXXXX)
trap 'rm -f -- "$tmp"' 0
printf '%s\n' "$policy" >"$tmp"
chmod 0440 "$tmp"
mv -fT -- "$tmp" "$rule"
)

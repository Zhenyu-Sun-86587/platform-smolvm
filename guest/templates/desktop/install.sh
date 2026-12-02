#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    echo "Usage: $0 <Debian System rootfs>" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
[ "$root" != / ] || { echo "use a prepared Debian guest rootfs" >&2; exit 2; }
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
for program in /usr/bin/Xtigervnc /usr/bin/openbox /usr/bin/x11vnc /usr/bin/thunar \
    /usr/bin/xdotool /usr/bin/xterm /usr/bin/python3 /usr/bin/xrandr /usr/bin/xauth \
    /usr/bin/dbus-run-session /usr/bin/import /usr/bin/xprop /usr/bin/xclip /usr/bin/xfconf-query \
    /usr/bin/xrdb /usr/sbin/ip /usr/bin/ss; do
    if ! chroot "$root" /usr/bin/test -x "$program"; then
        echo "Desktop dependency missing from template root: $program" >&2
        exit 1
    fi
done
chroot "$root" /usr/bin/python3 -c 'from gi.repository import Gio'
chroot "$root" /bin/sh -s -- --desktop <"$src/../system-debian/configure-sandbox-user.sh"
install -Dm644 "$src/sandbox-desktop.service" "$root/etc/systemd/system/sandbox-desktop.service"
install -Dm755 "$src/start-display" "$root/usr/local/libexec/sandbox-desktop-start"
install -Dm755 "$src/start-session" "$root/usr/local/libexec/sandbox-desktop-session"
install -Dm755 "$src/desktop-command" "$root/usr/local/libexec/sandbox-desktop"
install -Dm644 "$src/desktop-helper.py" "$root/usr/local/libexec/sandbox-desktop.py"

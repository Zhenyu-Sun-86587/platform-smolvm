#!/bin/sh
set -eu

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ] || { [ "$#" -eq 2 ] && [ "$2" != --check ]; }; then
    echo "Usage: $0 <Debian System rootfs> [--check]" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
[ "$root" != / ] || { echo "use a prepared Debian guest rootfs" >&2; exit 2; }
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
for program in /usr/bin/Xtigervnc /usr/bin/openbox /usr/bin/x11vnc /usr/bin/thunar \
    /usr/bin/xdotool /usr/bin/xterm /usr/bin/python3 /usr/bin/xrandr /usr/bin/xauth \
    /usr/bin/dbus-run-session /usr/bin/import /usr/bin/xprop /usr/bin/xclip /usr/bin/xfconf-query \
    /usr/bin/xrdb /usr/bin/feh /usr/bin/firefox-esr /usr/sbin/ip /usr/bin/ss; do
    if ! chroot "$root" /usr/bin/test -x "$program"; then
        echo "Desktop dependency missing from template root: $program" >&2
        exit 1
    fi
done
chroot "$root" /usr/bin/python3 -c 'from gi.repository import Gio'

mode=${2:---install}
asset() {
    if [ "$mode" = --check ]; then
        cmp -s "$src/$1" "$root$2"
    else
        install -Dm"$3" "$src/$1" "$root$2"
    fi
}
asset sandbox-desktop.service /etc/systemd/system/sandbox-desktop.service 644
asset start-display /usr/local/libexec/sandbox-desktop-start 755
asset start-session /usr/local/libexec/sandbox-desktop-session 755
asset viewer-gateway /usr/local/libexec/sandbox-desktop-gateway 755
asset desktop-command /usr/local/libexec/sandbox-desktop 755
asset desktop-helper.py /usr/local/libexec/sandbox-desktop.py 644
asset wallpaper.png /usr/local/share/sandbox-desktop/wallpaper.png 644
asset sandbox-browser /usr/local/bin/sandbox-browser 755
asset sandbox-terminal /usr/local/bin/sandbox-terminal 755
asset menu.xml /etc/xdg/openbox/sandbox-menu.xml 644
asset theme.ini /etc/gtk-3.0/settings.ini 644
asset gtkrc /etc/gtk-2.0/gtkrc 644
for app in browser terminal files; do
    asset "$app.desktop" "/usr/share/applications/$app.desktop" 644
done
if [ "$mode" = --check ]; then
    chroot "$root" systemctl is-enabled sandbox-desktop.service >/dev/null
    chroot "$root" /usr/bin/env -i HOME=/var/empty XDG_CURRENT_DESKTOP=Openbox /usr/bin/python3 - <<'APPS'
from gi.repository import Gio
visible = {a.get_id() for a in Gio.AppInfo.get_all() if a.should_show()}
assert visible == {"browser.desktop", "terminal.desktop", "files.desktop"}, visible
APPS
    grep -q '<name>Onyx</name>' "$root/etc/xdg/openbox/sandbox-rc.xml"
    exit
fi
chroot "$root" /bin/sh -s -- --desktop <"$src/../system-debian/configure-sandbox-user.sh"
# Keep the distro's shortcuts, window controls and mouse bindings.
chroot "$root" /usr/bin/python3 - <<'THEME'
import xml.etree.ElementTree as ET
ns = 'http://openbox.org/3.4/rc'
ET.register_namespace('', ns)
tree = ET.parse('/etc/xdg/openbox/rc.xml')
tree.find('ob:theme/ob:name', {'ob': ns}).text = 'Onyx'
menu = tree.find('ob:menu', {'ob': ns})
for item in menu.findall('ob:file', {'ob': ns}):
    menu.remove(item)
ET.SubElement(menu, '{' + ns + '}file').text = '/etc/xdg/openbox/sandbox-menu.xml'
for command in tree.iter('{' + ns + '}command'):
    if command.text in ('x-terminal-emulator', 'xterm'):
        command.text = '/usr/local/bin/sandbox-terminal'
tree.write('/etc/xdg/openbox/sandbox-rc.xml', encoding='utf-8', xml_declaration=True)
THEME
# XDG local overrides survive upgrades to the distro-provided launchers.
appdir="$root/usr/local/share/applications"
mkdir -p "$appdir"
for entry in "$root"/usr/share/applications/*.desktop; do
    id=${entry##*/}
    case $id in browser.desktop|terminal.desktop|files.desktop) continue ;; esac
    printf '[Desktop Entry]\nType=Application\nName=%s\nHidden=true\n' "$id" >"$appdir/$id"
done
chroot "$root" systemctl enable sandbox-desktop.service

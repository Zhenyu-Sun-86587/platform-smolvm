#!/bin/sh
set -eu

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ] || { [ "$#" -eq 2 ] && [ "$2" != --check ]; }; then
    echo "Usage: $0 <Debian System rootfs> [--check]" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
[ "$root" != / ] || { echo "use a prepared Debian guest rootfs" >&2; exit 2; }
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
for program in /usr/bin/Xtigervnc /usr/bin/openbox /usr/bin/setpriv /usr/bin/thunar \
    /usr/bin/xdotool /usr/bin/xfce4-terminal /usr/bin/tint2 /usr/bin/python3 /usr/bin/xrandr /usr/bin/xauth \
    /usr/bin/dbus-run-session /usr/bin/import /usr/bin/xprop /usr/bin/xclip /usr/bin/xfconf-query \
    /usr/bin/xsetroot /usr/bin/feh /usr/bin/firefox-esr /usr/sbin/ip /usr/bin/ss; do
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
asset viewer-gateway.py /usr/local/libexec/sandbox-desktop-gateway.py 644
asset thunar.xml /etc/xdg/xfce4/xfconf/xfce-perchannel-xml/thunar.xml 644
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
for file in themerc close.xbm max.xbm max_toggled.xbm iconify.xbm; do
    asset "BoxdDark/openbox-3/$file" "/usr/share/themes/BoxdDark/openbox-3/$file" 644
done
asset tint2rc /etc/xdg/tint2/sandbox.tint2rc 644
asset fonts/local.conf /etc/fonts/local.conf 644
asset fonts/InterVariable.ttf /usr/local/share/fonts/inter/InterVariable.ttf 644
asset fonts/Inter-LICENSE.txt /usr/local/share/doc/fonts-inter/LICENSE.txt 644
asset firefox/policies.json /etc/firefox-esr/policies/policies.json 644
asset firefox/policies.json /usr/lib/firefox-esr/distribution/policies.json 644
asset firefox/start.html /usr/share/sandbox-desktop/start.html 644
if [ "$mode" != --check ]; then
    chroot "$root" /bin/sh -s -- --desktop <"$src/../system-debian/configure-sandbox-user.sh"
    chroot "$root" /bin/sh -s <"$src/../system-debian/ensure-dev-user.sh"
fi

seed() {
    asset "$1" "/usr/share/sandbox-desktop/$1" 644
    if [ "$mode" = --check ]; then
        cmp -s "$src/$1" "$root/home/sandbox/$2"
    else
        chroot "$root" runuser -u sandbox -- install -Dm644 "/usr/share/sandbox-desktop/$1" "/home/sandbox/$2"
    fi
}
seed gtk.css .config/gtk-3.0/gtk.css
seed terminalrc .config/xfce4/terminal/terminalrc
seed accels.scm .config/xfce4/terminal/accels.scm
if [ "$mode" != --check ]; then
    chroot "$root" runuser -u sandbox -- install -d -m 0700 /home/sandbox/.mozilla/firefox/sandbox
fi
seed firefox/user.js .mozilla/firefox/sandbox/user.js
seed firefox/userChrome.css .mozilla/firefox/sandbox/chrome/userChrome.css
if [ "$mode" = --check ]; then
    [ "$(chroot "$root" systemctl is-enabled sandbox-desktop.service)" = static ]
    [ ! -L "$root/etc/systemd/system/multi-user.target.wants/sandbox-desktop.service" ]
    chroot "$root" /usr/bin/env -i HOME=/var/empty XDG_CURRENT_DESKTOP=Openbox /usr/bin/python3 - <<'APPS'
from gi.repository import Gio
visible = {a.get_id() for a in Gio.AppInfo.get_all() if a.should_show()}
assert visible == {"browser.desktop", "terminal.desktop", "files.desktop"}, visible
APPS
    grep -q '<name>BoxdDark</name>' "$root/etc/xdg/openbox/rc.xml"
    cmp "$root/etc/xdg/openbox/rc.xml" "$root/home/sandbox/.config/openbox/rc.xml"
    exit
fi
# Retain the distro's keyboard navigation and mouse bindings.
chroot "$root" /usr/bin/python3 - <"$src/configure-openbox.py"
chroot "$root" runuser -u sandbox -- install -Dm644 /etc/xdg/openbox/rc.xml /home/sandbox/.config/openbox/rc.xml
chroot "$root" fc-cache -f /usr/local/share/fonts/inter
# XDG local overrides survive upgrades to the distro-provided launchers.
appdir="$root/usr/local/share/applications"
mkdir -p "$appdir"
for entry in "$root"/usr/share/applications/*.desktop; do
    id=${entry##*/}
    case $id in browser.desktop|terminal.desktop|files.desktop) continue ;; esac
    printf '[Desktop Entry]\nType=Application\nName=%s\nHidden=true\n' "$id" >"$appdir/$id"
done
rm -f "$root/etc/systemd/system/multi-user.target.wants/sandbox-desktop.service"
rm -f "$root/usr/local/libexec/sandbox-desktop-gateway"

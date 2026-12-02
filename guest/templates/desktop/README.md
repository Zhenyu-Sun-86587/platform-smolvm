# Debian System Computer Use profile

Prepare the Debian System image with the normal identity and Guest Agent components.
Install the desktop packages in that root filesystem:

```sh
apt-get install --no-install-recommends tigervnc-standalone-server \
    openbox x11vnc thunar xdotool xterm python3 python3-gi x11-xserver-utils \
    x11-utils xauth dbus-x11 libgtk-3-bin imagemagick fonts-dejavu-core xfonts-base \
    xclip xfconf iproute2
guest/templates/desktop/install.sh "$rootfs"
```

Import the resulting root image and register a System template with
`desktop_profile: computer-use-v1`. Declare TCP 5900 as a private Worker
`vnc` service on the machine's managed attachment. Start the machine before
opening Desktop or using Computer Use. To inspect it from a provisioned Guest,
run `printf '{}' | /usr/local/libexec/sandbox-desktop display`.

The first managed request starts `sandbox-desktop.service`. Xtigervnc uses
an X authentication cookie on display :54 and a private Unix socket for
framebuffer geometry. Xtigervnc, Openbox, Thunar, XTerm, and x11vnc all run
as the non-login account `sandbox-desktop`.
The VNC listener accepts the Worker router's IPv4 gateway address, and the
platform checks the Desktop session and credential for the private tunnel.
Guest managed execution continues to use root. The graphical user's home is
`/var/lib/sandbox-desktop` and graphical programs use that user's UID, groups,
and file permissions. General M08 file transfers run as Guest root.
Desktop drops require an active viewer and a destination directory owned by
the desktop account. The System Agent sets that account's ownership in
private staging before publishing each file or directory.

The installer moves an older `/home/sandbox-desktop` and its contents to the
service home, preserving the desktop account's UID and GID. The interactive
account `sandbox` works in `/home/sandbox/workspace`. The legacy path
`/workspace` points to this directory.

Registering desktop entries for installed applications makes them available
from the launcher. Thunar's directory title uses its full local path and the
helper reads it from the topmost visible Thunar window. If no local path is
available, the file-drop probe reports the graphical home. XTerm is configured
to paste the graphical clipboard with Ctrl+V.

A viewer resizes the X server while hold is released. When hold is active,
the viewer fits the fixed framebuffer to its viewport. The display state lives
in the running operating system, so saving and restoring that operating system
preserves hold while a fresh boot resets it. Screenshots support PNG, JPEG,
and WebP. Reduce crop or scale if the encoded screenshot exceeds the 10 MiB
capture limit.

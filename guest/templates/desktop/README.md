# Debian System Computer Use profile

Prepare the Debian System image with the normal identity and Guest Agent components.
Install the desktop packages in that root filesystem. The self-host enricher configures the signed Mozilla APT repository for Firefox ESR on the existing Bullseye image.

```sh
apt-get install --no-install-recommends tigervnc-standalone-server \
    openbox x11vnc thunar xdotool xfce4-terminal tint2 python3 python3-gi x11-xserver-utils \
    x11-utils xauth dbus-x11 libgtk-3-bin imagemagick fonts-dejavu-core xfonts-base \
    xclip xfconf iproute2 firefox-esr feh gnome-themes-extra librsvg2-common papirus-icon-theme fonts-jetbrains-mono
guest/templates/desktop/install.sh "$rootfs"
```

Import the resulting root image and register a System template with
`desktop_profile: computer-use-v1`. Declare TCP 5900 as a private Worker
`vnc` service on the machine's managed attachment. Start the machine before
opening Desktop or using Computer Use. To inspect it from a provisioned Guest,
run `printf '{}' | /usr/local/libexec/sandbox-desktop display`.

The enabled desktop service starts during boot. Xtigervnc on display :54
exposes framebuffer geometry over a private Unix socket. Xtigervnc and x11vnc
run as the non-login `sandbox-desktop` account. Openbox and its applications
run as `sandbox`, whose home and workspace are also used by the shell.
The root-owned VNC allow file is refreshed from the managed default gateway
on access, including after a warm fork. The platform checks the viewer session
and credential before opening its private tunnel.

The installer moves an older `/home/sandbox-desktop` and its contents to the
service home, preserving the desktop account's UID and GID. The interactive
account `sandbox` works in `/home/sandbox/workspace`. The legacy path
`/workspace` points to this directory.

The graphical launcher and Openbox menu offer Browser, Terminal, and Files.
Firefox ESR opens a local dark search page with a seeded per-user profile.
Thunar opens the workspace with Papirus icons. XFCE Terminal opens a login Bash
in the same directory and supports Ctrl+V clipboard paste. The bottom dock
launches those three apps and restores minimized windows. Super+Left and
Super+Right tile the focused window. BoxdDark supplies the Openbox decorations.
Inter Variable v4.1 is distributed with its SIL Open Font License in `fonts/`.
The 1920 × 1080 wallpaper fills the display at startup and after viewer resizes.

Desktop drops retain the Agent's dedicated ownership rule. The helper selects
a visible Thunar directory owned by `sandbox-desktop`, or the service home at
`/var/lib/sandbox-desktop`. Normal workspace uploads use the Files API.

A viewer resizes the X server while hold is released. When hold is active,
the viewer fits the fixed framebuffer to its viewport. The display state lives
in the running operating system, so saving and restoring that operating system
preserves hold while a fresh boot resets it. Screenshots support PNG, JPEG,
and WebP. Reduce crop or scale if the encoded screenshot exceeds the 10 MiB
capture limit.

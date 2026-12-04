# Debian System Computer Use profile

Prepare the Debian System image with the normal identity and Guest Agent components.
Install the desktop packages in that root filesystem. The self-host enricher configures the signed Mozilla APT repository for Firefox ESR on the existing Bullseye image.

```sh
apt-get install --no-install-recommends tigervnc-standalone-server \
    openbox thunar xdotool xfce4-terminal tint2 python3 python3-gi x11-xserver-utils \
    x11-utils xauth dbus-x11 libgtk-3-bin imagemagick fonts-dejavu-core xfonts-base \
    xclip xfconf iproute2 firefox-esr feh gnome-themes-extra librsvg2-common papirus-icon-theme fonts-jetbrains-mono
guest/templates/desktop/install.sh "$rootfs"
```

Import the resulting root image and register a System template with
`desktop_profile: computer-use-v1`. Declare TCP 5900 as a private Worker
`vnc` service on the machine's managed attachment. Start the machine before
opening Desktop or using Computer Use. To inspect it from a provisioned Guest,
run `printf '{}' | /usr/local/libexec/sandbox-desktop display`.

The desktop service is static. A viewer connection or Computer Use request
starts it and waits for the X display, wallpaper, Openbox, dock and RFB gateway.
Xtigervnc runs as the non-login `sandbox-desktop` account and exposes native
RFB over a private Unix socket. The TCP 5900 gateway checks the source against
the current private default gateway for each connection. The platform verifies
the session and credential before opening the private tunnel. Openbox and its
applications run as `sandbox` in the same service cgroup.

On a libkrun root disk with at least 4 MiB read-ahead, platformd temporarily
sets the guest disk to 128 KiB read-ahead for startup. On guests with the full
CPU set available, the desktop initializes on one vCPU. A transient guest
systemd unit restores both settings when the desktop becomes ready or startup
fails. Running desktop apps have the guest's normal CPU allocation.

The service exits after 300 seconds without a connected viewer or a desktop
API call. A connected viewer can remain motionless indefinitely. Set
`SANDBOX_DESKTOP_IDLE_SECONDS` in the unit environment to change the interval,
or set it to `0` to disable expiry. After idle shutdown the next request creates
a fresh display and desktop session.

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

## 离线装入 Guest 浏览器

在带桌面组件的 Debian v7 rootfs 上装入 Playwright Core 1.65.2 和 Chromium
revision 1255（159.0.8154.6）。Playwright 使用其 driver 下的 `package`
目录，Chromium 使用解包后的 `chrome-linux64` 目录。用同一批次的候选代码运行：

```sh
guest/templates/desktop/install-playwright.sh "$ROOTFS" "$CHROME_LINUX64" "$PLAYWRIGHT_CORE"
guest/templates/guest-identity/install.sh "$ROOTFS" "$GUEST_BINARIES"
```

镜像已有的 Node 24.22.1 和 Firefox ESR 自带的 NSS、NSPR 库供浏览器使用。
独立脚本从 `sandbox-playwright` 启动。常驻桌面浏览器由 `sandbox-browser`
操作，使用桌面用户的持久配置目录。

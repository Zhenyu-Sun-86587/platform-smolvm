# Debian System guest services

Use a prepared Debian Linux x86-64 root filesystem with `systemd-sysv` installed. Place the required binaries in a single directory and run the installer against the template root before assembling its ext4 root disk.

```sh
guest/templates/system-debian/install.sh "$rootfs" "$binaries" "$managed_uplink"
```

The installer enables `smolvm-agent.service` and `sandbox-taskd.service` in the guest. Supply a musl `smolvm-agent` built with the System service entry point and Linux x86-64 builds of `taskd`, `taskctl` and `task-runner`.

When run as root against a prepared guest, the installer configures the Bash
account `sandbox` and its passwordless sudo rule. UID 1000 is used when free.
The shell and saved-file views use the directory `/home/sandbox/workspace`.
The installer migrates any existing `/workspace` contents there and leaves
`/workspace` as a relative symlink for existing task, shell and Files API
clients. Both paths also resolve inside a mounted offline image. Name
collisions between populated directories require manual reconciliation.
Existing desktop profiles keep their non-login `sandbox-desktop` identity and move its home to
`/var/lib/sandbox-desktop`. The template installer itself runs offline.
Use `packaging/install/selfhost/enrich-debian-rootfs.sh` on the assembled image
to install sudo and the developer tools from the image's Debian package suite.

Prepare a detached copy for a new template generation. For example, with
`candidate` set to the copy's path, run the following from the checkout.

```sh
sudo packaging/install/selfhost/enrich-debian-rootfs.sh --dry-run "$candidate"
sudo packaging/install/selfhost/enrich-debian-rootfs.sh "$candidate"
```

The dry run checks ext4 and reports image and host free space. Apply requires
access to the guest's signed APT repositories for missing Debian packages and the pinned official GitHub CLI archive when installing gh. It stages changes beside the
candidate, grows small filesystems as needed and prints the final SHA-256.
On the legacy Bullseye image it also clears four known temporary SSH private
keys by exact hash. Import the result using a new root generation and template
ID. When deploying the enricher outside the checkout, copy `configure-sandbox-user.sh`,
`selfhost-dns.py`, `selfhost-dns.service`, `selfhost-resolv.path` and
`selfhost-resolv.service` alongside it. When the base contains a desktop, preserve the sibling `desktop/` template directory and its `../system-debian/configure-sandbox-user.sh` path, or run the enricher directly from a checkout. To publish a self-host release, stage the
prepared disk at `guest/system-debian.ext4` in the release artifacts directory.
The packager gives this disk precedence over the original archive.

The all-in-one installer registers the managed network `10.203.0.0/24` and
connects its router to the host uplink over `169.254.245.0/30`. Reserve these
ranges for the installation. The worker host needs iproute2, util-linux, nftables
and a routable IPv4 DNS server in its resolver configuration. The guest first
asks its Worker gateway for private and host-bound names. For public names
absent there, its loopback DNS service sends the original request to the host's
resolver through the transit link. The installer reattaches the uplink when the
Worker recreates its router namespace.

Set `managed_uplink` to the interface assigned to the guest identity service. The installer marks just that interface unmanaged by systemd-networkd. The identity service configures the uplink address and routes.

Use libkrun's block root and PID 1 settings to boot the Debian init from the root disk. The Agent serves health and foreground command requests over the private vsock. The task daemon serves its existing guest-local socket.

On templates with Debian OpenSSH installed, the installer also configures `sandbox-managed-sshd.service` on guest TCP port 2222. This listener uses its own key and authorization files under `/etc/ssh/sandbox-managed`. Set `managed_ssh` to `true` in the registered System template specification to provision keys through the execution-scoped Agent. The guest helper verifies the key presented by the actual listener. A rotation restarts the managed listener only when it was active. Initial provisioning starts the listener when its unit is enabled.

## Guest CLI and coding agent tools

The self-host Control Plane uses the installed Linux `sandboxctl` release and
the bundled guest Skill to synchronize managed System guests through their
scoped Guest Agent. Warm inventory inherits them from the prepared source.
Running machines synchronize in the background and sleeping machines on their
next start. On a cold boot, the initial Guest handshake starts installation
alongside SSH hostname setup. Managed SSH and user exec wait for confirmation
on the current execution. A synchronization failure returns a retryable error
while the background update continues. Installation uses the machine's writable
filesystem and the existing immutable template generation.

The machine has one `sandboxctl-guest` Skill with links in the standard skill
directories for Codex, Claude Code and OpenCode. User and repository instruction
files keep their original contents. From a source guest, run
`sandboxctl guest agent harnesses CHILD` to check the destination before starting
an agent session.

On a Linux x86-64 child, the owner can prepare a missing provider tool.

```sh
sudo sandboxctl-install-agent codex
sudo sandboxctl-install-agent claude
sudo sandboxctl-install-agent antigravity
```

The Codex installer downloads the [official 0.172.0 release](https://github.com/openai/codex/releases/tag/rust-v0.172.0).
The Claude installer uses [Node.js 24.22.1](https://nodejs.org/dist/v24.22.1/)
and the locked [Anthropic Agent SDK 0.3.332](https://github.com/anthropics/claude-agent-sdk-typescript/releases),
which provides Claude Code 2.1.332. The installer verifies the downloaded
archives against pinned hashes and the npm packages against the committed lock.
It leaves existing provider installations in place. Agent packages are fetched
on request inside the child, so a new release can reuse its existing Debian image.

For Antigravity, the helper downloads `agy` 1.5.24 from [Google's CLI distribution](https://antigravity.google/docs/cli/tutorial/)
and verifies its pinned SHA-512. The updated Platform release supplies the
matching guest adapter and keeps support for the previously verified 1.5.18.

After installing a tool, an owner can configure the child's model account in
Sandbox Platform. To use a provider login already stored in the guest, sign in
as the `sandbox` account on that child and select `--guest-account` when
starting the session. For Codex use `sudo -u sandbox -H codex login --device-auth`.
Check `sandboxctl guest agent harnesses CHILD` again before dispatching work.

## Software desktop

The self-host importer recognizes enriched images containing the managed desktop helper and registers `computer-use-v1`. On v6, opening Desktop or using a Computer Use API starts the graphical session on demand. A gateway on TCP port 5900 forwards the private Worker connection to TigerVNC. The guest releases the desktop after five minutes without a viewer or desktop API activity.

For an independently managed desktop, use a software X11 display such as Xvfb and a VNC server such as x11vnc in the guest. Run the desktop services under a dedicated guest account and configure the VNC listener and credentials inside the guest. Register the template with `desktop_profile: software-vnc-v1` and publish its VNC port as a private `vnc` service on the Worker-managed network. The console opens a Desktop session for that service and connects with a one-use ticket. The session lease ends when the user closes it or its TTL expires. Reconnect with a new ticket while the lease is active and use a new session after an execution change.

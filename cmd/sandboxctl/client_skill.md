---
name: sandboxctl
description: Manage Sandbox Platform workspaces and use the installed sandboxctl command tree.
---

# Sandbox Platform CLI

CLI release CLIENT_RELEASE_VERSION. Run `sandboxctl client update --binary /path/to/sandboxctl --skills` with a downloaded release artifact to update this Skill.

- Check identity with `sandboxctl --json profile status`. Sign in with `sandboxctl auth login` or a one-time `sandboxctl pair <pair-code>` from Web Console Settings → Devices.
- Run `sandboxctl --json machines list` and use machine IDs for repeatable commands. Run `sandboxctl machines --help` to discover supported operations. With an operation ID, run `sandboxctl operations show OPERATION_ID`.
- Use `sandboxctl ssh MACHINE` for a raw SSH stream. Use `sandboxctl ssh-config sync --install` to install the OpenSSH Include before calling standard `ssh`, `scp`, or `rsync` with a generated alias.
- A live fork duplicates running workspace state. Consult `sandboxctl machines fork --help`, specify the originating machine, and follow the returned operation ID. A managed branch may apply a child lifecycle policy and further setup, so consult the available command help before choosing it.
- Use `sandboxctl local devices` to display sharing devices, and `sandboxctl local ls --device DEVICE` to list their explicitly approved shares. Never request a file or clipboard image unless the user authorizes it.

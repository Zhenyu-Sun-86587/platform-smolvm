---
name: sandboxctl
description: Manage Pocket workspaces and use the installed pock command tree.
---

# Pocket CLI

CLI release CLIENT_RELEASE_VERSION. Run `pock client update --binary /path/to/pock --skills` with a downloaded release artifact to update this Skill.

- Check identity with `pock --json profile status`. Sign in with `pock auth login` or a one-time `pock pair <pair-code>` from Web Console Settings → Devices.
- Run `pock --json machines list` and use machine IDs for repeatable commands. Run `pock machines --help` to discover supported operations. With an operation ID, run `pock operations show OPERATION_ID`.
- Use `pock ssh MACHINE` for a raw SSH stream. Use `pock ssh-config sync --install` to install the OpenSSH Include before calling standard `ssh`, `scp`, or `rsync` with a generated alias.
- A live fork duplicates running workspace state. Consult `pock machines fork --help`, specify the originating machine, and follow the returned operation ID. A managed branch may apply a child lifecycle policy and further setup, so consult the available command help before choosing it.
- Use `pock local devices` to display sharing devices, and `pock local ls --device DEVICE` to list their explicitly approved shares. Never request a file or clipboard image unless the user authorizes it.

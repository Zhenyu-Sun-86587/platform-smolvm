# Pocket CLI

Run bare `pock` in a terminal to open the interactive shell and its
first-login prompt. Use `--no-animation` for a static welcome. The shell
shares the commands and saved profiles described below. See the
[terminal and macOS guide](../../packaging/macos/README.md) for details.

For a self-signed HTTPS server, open **Settings → Devices** in the Web Console, generate a pair code, and run the displayed `pock pair dfp1_…` command. The code expires in five minutes and signs in one device. The profile saves the exact server certificate fingerprint. After a certificate rotation, generate a fresh code.

For browser sign-in, run `pock auth login https://your-host:8443`. If prompted about a self-signed certificate, compare the SHA-256 fingerprint with the server's fingerprint before accepting. Use `pock auth status --json` to inspect the profile and `pock auth logout` to revoke its device credential.

When a server changes URL, sign in to a new profile, or use `pock auth logout --local-only` to clear the old local profile if the old URL is unreachable. Local-only logout does not revoke the device; revoke it in **Settings → Devices**.

Run `pock login --url https://PLATFORM --token-stdin` and send a
Platform API token on stdin. The CLI can also read `SANDBOX_TOKEN`. Use
`--ca-file` for a Platform CA missing from your system trust store. Use generated resource IDs in scripts
and arbitrated writes. Workspace commands also accept `name:DISPLAY NAME`
for an exact, unique display name. Quote a name containing spaces. For
mutation replay or explicit revision or generation guards, use the original
machine ID.

| Workflow | Commands and defaults |
| --- | --- |
| Workspace | `machines create NAME --template TEMPLATE` starts the new workspace by default. Use `--start=false` to leave it stopped. `machines show MACHINE`, `machines rename MACHINE NAME`, `machines config get MACHINE`, `machines config set MACHINE --body JSON`, and `machines resources MACHINE` expose requested and applied settings. Existing `machines patch` and `machines resize` remain available. |
| Guest | `exec MACHINE -- COMMAND ...` retains its bounded initial wait. `exec --follow MACHINE -- COMMAND ...` follows stdout and stderr through the Guest exit. `exec --tty MACHINE -- COMMAND ...` attaches a raw terminal. `ssh MACHINE [--user pock\|root] [-- COMMAND ...]` opens the managed API terminal. `ssh-config sync` manages native OpenSSH aliases. `execs output` and `files list/get/put` remain available. `files list` accepts `--limit` and `--cursor`. `files get MACHINE PATH -` writes raw file bytes. |
| Live Fork | `machines live-fork MACHINE CHILD_NAME` requires native resource independence. `machines fork-batch MACHINE CHILD... [--admission all_or_reject\|best_effort] [--volume-policy clone]` requires native independent children and defaults to all-or-reject admission. `operations retry OPERATION` retries eligible failed targets from the original fork cut. |
| VM state | `snapshots capture-vm MACHINE [--label LABEL]`, `snapshots restore-vm SNAPSHOT NAME`, and `snapshots rollback-vm MACHINE SNAPSHOT` require a full VM state point. Restore and rollback accept `--volume-restore-policy exact\|clone_conflicts` and default to `clone_conflicts`. Use `snapshots get SNAPSHOT` for capture evidence and `operations get OPERATION --json` for the restore result and volume map. |
| Power | `machines standby` and `machines hibernate` preserve a qualified live execution. `machines wake-full MACHINE --from standby\|hibernated` restores the specified kind of preserved state. `machines cold-start MACHINE` requires a stopped source. Existing `start`, `stop`, `pause`, `resume`, and `wake` retain their prior dispatch rules. |
| Entry points | `services list MACHINE`, `services status SERVICE`, and `services endpoint SERVICE` report stored configuration and scoped observations. `port-forward SERVICE` opens an authorized tunnel. Passive service commands acquire no Guest access. |
| Storage and network | `volumes new NAME --capacity-bytes BYTES --runtime-instance RUNTIME` creates a block volume. `volumes snapshots` manages immutable entries and `volumes attachments` works with offline attachments. `networks` lists registered private networks, `networks attachment MACHINE` reads current attachment, and `networks set-defaults` edits the defaults for new System workspaces. |
| Automatic lifecycle | `lifecycle status MACHINE` shows desired and applied policy, blockers and any Worker evidence. `lifecycle set MACHINE --policy JSON` edits the override. `lifecycle defaults get` and `lifecycle defaults set --policy JSON` read and patch installation defaults. `leases acquire MACHINE --semantics-version 2`, `leases list`, `leases renew`, and `leases release` use the existing bounded running lease. The acquire default stays at version 1. |
| Legacy operations | `machines fork` retains its compatibility default and accepts the existing `--require-independent`. `snapshots capture` retains managed-task capture by default and accepts the existing `--capture-mode vm`. Generic restore and rollback follow the stored snapshot mode. |

Operation commands print a short status by default. Use `--json` for the
complete receipt, including the operation ID and detailed result. Exit status 0
means success, including an accepted mutation when using `--no-wait`.
Terminal failures, cancellation, recovery-required operations and API errors
use exit status 1. A succeeded operation retains exit status 0 when its effect
is partial or unknown. Pass `--strict-result` to require a confirmed complete result and
return 1 for partial or unknown effects. The operation's stage, effect and child results are
preserved in JSON output. A local operation wait timeout uses exit status
124. Use the ID in the JSON error or `pock --json operations list` to
find the original operation, then run `pock operations wait OPERATION`.
When the server cannot confirm a mutation
effect, keep the original control epoch, idempotency key, revision, request
and target. The CLI prints the intent flags for a lost or uncertain reply. In JSON mode,
the single error object contains the original intent. The transport does not
resend a mutation once transmission may have begun. Verify the original
effect before deciding what to do next.

`--json` emits compact JSON for management results. API errors and wait
timeouts retain structured fields on stderr. Guest binary downloads,
PTY output and SSH remain raw streams. PTY input and window-size changes
are sent to the bound Guest execution. `exec --follow` copies stdout and
stderr independently and exits with the Guest status on a confirmed exit.
With `--json --follow`, exec emits one JSON result per observed output page.
An interrupted stream may have given the recipient a prefix of the output.

## Shortcuts

`pock new [NAME]` creates a machine from the latest usable template for
the server’s preferred boot mode. In a terminal, omitting the name prompts
with an available two-word suggestion. Press Enter to accept it, or type a
name. Scripts that omit the name receive an automatically generated slug. Pass
`--template ID` or `--from-snapshot SNAPSHOT` to choose the source. System
templates use a local runtime supporting `boot.system` or automatic placement
when a capable remote worker is available. After creation, the terminal shows
the machine ID, size, source, elapsed time and connection commands. Press
Enter at the connection prompt to open the running machine’s shell, or type
`n` to exit. Use `--no-connect` to skip that prompt. Use `-c` or `--connect`
to connect immediately. Piped commands and `--json` run without prompts.

`ls`, `snapshots list [MACHINE]` and `disks list` show one page as a table.
`machine get MACHINE` summarizes the machine. `auth status` shows the saved
profile without checking whether the server still accepts the credential.
Pass `--json` to any of these commands for the complete structured result.

`pock start MACHINE`, `pock stop MACHINE`, and `pock reboot MACHINE` are
shortcuts for the corresponding `pock machine` commands, with the same flags.

Without sizing flags or organization size defaults, `pock new` uses a ready,
compatible System warm instance at its existing size if one is available;
otherwise it cold-boots with 2 vCPUs and 4 GiB of memory. `--size` accepts
`1c0.5g`, `1c1g`, `2c2g`, `2c4g`, `4c4g`, `4c8g`, and `8c16g`. Override either
dimension with `--cpu` or `--memory-mib`. Explicit sizing only uses warm stock
matching the resolved size.

Inside a managed sandbox, `pock new [NAME]` without management credentials or a
profile uses Guest access. It takes compatible warm stock within its granted
CPU and memory limits before falling back to the granted size (2 vCPUs and
4 GiB for newly enabled Guest access). For previously enabled Guest access,
the owner can reapply it to adopt the new limit. Manually issued grants retain
their specified size.

| Command | Behavior |
| --- | --- |
| `fork MACHINE TARGET [--count 1..20]` | Creates one independent child named TARGET, or a batch named TARGET-1 through TARGET-N. The default `--memory-fork-backend auto` negotiates the best eligible backend. Use `native` or `kernel_cow` to override. A stopped source can use `machines clone MACHINE TARGET`. |
| `snap save MACHINE NAME` | Saves a named full VM checkpoint on System, or a clean managed-task snapshot on OCI. `--clean` requests a cloneable managed-task snapshot. `--recovery` requests a managed-task recovery snapshot. `snapshot save` is equivalent. |
| `rollback MACHINE SNAPSHOT` | Accepts a snapshot ID, current name, or NAME@VERSION. VM rollback saves a rescue StatePoint on the Worker. |
| `machines create NAME --from-snapshot SNAPSHOT` | Creates a machine from a snapshot ID, current name or NAME@VERSION. The snapshot supplies the configuration. |
| `machines create NAME --template TEMPLATE [--cold-boot]` | Uses an eligible warm template pool by default. `--cold-boot` (also `--cold-start`) requests a fresh boot. The Worker selects the best eligible memory fork profile automatically. Use `--memory-fork-profile native` to opt out, or `--memory-fork-profile kernel_cow_anon_v1` to require fixed anonymous memory on a compatible System Worker. |

The three top-level machine shortcuts accept bare display names, `name:DISPLAY NAME` and machine IDs. Use `name:` for display names starting with `m_` or snapshot names starting with `snap_`. A name used for rollback resolves to its current fixed snapshot ID before the write. Use fixed IDs for replay. Machine IDs, snapshot selectors and Fork backend values are available through `pock completion bash|zsh|fish|powershell`.

Use `agents` or `agent` for managed Agent Sessions. `agents watch SESSION [--after-seq N]` follows events. `agents branch CHILD_MACHINE SOURCE_SESSION FORK_OPERATION` starts from a managed Fork boundary. See the [Agents quickstart](../../docs/AGENTS_QUICKSTART.md).

For a self-hosted Worker, run `packaging/install/selfhost/doctor.sh --json` to inspect host prerequisites and the eligible automatic Fork backend. Preview the optional kernel installation or rollback with `packaging/install/selfhost/kernel-cow-wizard.sh --dry-run` or `--rollback --dry-run`.

## Incremental Workspace Handoff & Handback

`pock handoff` and `pock handback` incrementally synchronize a local directory with a machine workspace (defaulting to `~/workspace/<directory-name>`, non-flat, leaving no archive files behind) using Stat-Cache scanning, Mutagen-style three-way reconciliation, zero-byte local copies for renames, and FastCDC content-defined chunking for large files.

```bash
# Hand off current directory to ~/workspace/<dir-name>
pock handoff my-machine

# Subsequent runs in the same directory remember the machine and remote path (~/.pock/handoff/)
pock handoff
pock handback --diff
pock handback

# Options: --dest, --src, --from, --exclude, --all, --no-git, --clean, --force, --dry-run, --env, --connect
pock handoff status
pock handoff list my-machine
```

## Managed OpenSSH

`pock login --url https://PLATFORM --browser` authorizes this device,
saves its profile, and installs a single Include in `~/.ssh/config`.
`--no-ssh-config` saves only the profile. An API token can use `pock ssh`
but cannot enroll the native SSH device key.
Use `--ssh-config PATH` to choose a separate OpenSSH configuration file
and point ssh, scp or VS Code Remote SSH at that file. The default profile
is named `default`. Select another using `--profile NAME` or `SANDBOX_PROFILE`.
Use `pock ssh-config sync --install` to switch the Include to a different
saved profile or origin.

Use `ssh myapp.pock`, `ssh root@myapp.pock`, `scp file myapp.pock:/tmp/`,
or select `myapp.pock` in VS Code Remote SSH. The Include records the real
hostname, dedicated TCP port, `pock` user, local identity file, and pinned
machine host key. OpenSSH connects directly to the SSH gateway; neither
the CLI nor the menu bar app needs to run. The gateway checks the enrolled
device key and machine permission before requesting wake. It supports SSH
sessions, SFTP, and local/dynamic forwarding, not reverse forwarding.

Aliases come from unique visible workspaces whose names are ASCII DNS
labels. With the OpenSSH Include installed, successful local machine
creation, fork, restore, rename, and deletion refresh aliases. After
`--no-wait`, use `pock operations wait OPERATION` or
`pock machines list` to refresh once changes are visible. A new alias can
appear after the operation completes: the daemon also refreshes when the
gateway announces a ready SSH endpoint or another client changes a machine.
Use `pock ssh-config sync` for a manual refresh. A deleted machine stops
admitting connections immediately; an older pin rejects any replacement
machine that reuses its TCP port. An ambiguous name gets no `.pock` alias.
The sync command prints the generated config path for use with
`ssh -F PATH` or an OpenSSH Include.

`pock ssh myapp` (also `pock connect myapp`) opens the separate API terminal
over HTTPS with the profile credential or an explicit API token. It works
without the native SSH gateway and supports `pock` (default) and `root`.
It does not fall back to an OpenSSH proxy. When the native gateway is
disabled, alias sync writes no host entries.

Self-hosted deployments opt in on the Platform:

```yaml
gateway:
  apps_domain: apps.cluster.example.com
  ssh:
    listen_ip: 10.10.0.112
    port_range: [10000, 19999]
```

Point `*.apps.cluster.example.com` at the shared edge. Route HTTPS on 443
with a matching wildcard certificate and forward the configured SSH port
range as raw TCP to the platform listener; an HTTP reverse proxy does not
forward native SSH. The management origin stays separate.

The HTTPS URL and native SSH endpoint share a machine-name hostname, for
example `quiet-summit.apps.cluster.example.com`. Names are normalized to
DNS labels; collisions get a numeric suffix such as `quiet-summit-2`.
Committed machine changes trigger background hostname and SSH port allocation
without creating per-machine DNS records. Creation, start, and fork do not wait for either;
HTTPS does not wait for SSH. A rename keeps the assigned hostname and
port but updates the local `.pock` alias. Deleted hostnames are not reused.

## Background client and owner-device sharing

`pock daemon start` starts this profile's per-user daemon. `daemon status` also
works when it is stopped. Use `daemon settings --ssh-sync=false` to pause background
OpenSSH synchronization. Restore it with `--ssh-sync=true`. To create the Include
on a fresh profile, use `pock ssh-config sync --install`. The Include and
standard SSH, SCP and rsync commands remain available after `daemon stop`.

Local sharing stays off until a browser-authorized device enables it with
`pock daemon settings --bridge=true`. Share individual files by name with
`pock local share add NAME /path/inside/home`. Remove an approval with
`pock local share remove NAME`. A remote device can only request an approved
name. The daemon rejects symlink paths and files over 100 MiB. Clipboard sharing
requires explicitly publishing a PNG with `pock local clipboard publish FILE`
or the menu bar app. The published image can be requested for two minutes.

```sh
pock local devices
pock local ls --device DEVICE
pock local read NAME --device DEVICE --head 20
pock local clipboard read --device DEVICE > clipboard.png
```

An explicit device selector is an ID, exact label or unique prefix. An unavailable
selection returns its error. With no selector, the Platform uses the authenticated
source device when present, or the recently connected account device otherwise.
Read output is a byte stream. `--json` reports the selected device on stderr for
file and image streams.

On macOS, `pock menubar`, `menubar start`, and `menubar show` show the
menu bar app. Use `menubar hide` to hide its icon, `menubar stop` to quit it,
and `menubar restart` to relaunch it. `menubar status --json` reports the
installation path and whether the app is running.

## Client installation

`pock version` prints the installed CLI version. `pock update` (`pock upgrade`)
checks for the latest release and updates the local installation in place,
including Pocket Menu if installed. It keeps your existing settings and does not
update the server. `pock update --print` only prints the manual installer command.

Install the release client on Linux or macOS (Intel or arm64) with this command.

```sh
curl -fsSL https://raw.githubusercontent.com/Zhenyu-Sun-86587/platform-smolvm/main/install-client.sh | sh
```

The installer verifies each download, places `pock` in `~/.local/bin`,
and installs its CLI Skill. The macOS installer uses one Pocket Menu archive
for both the app and the CLI. On first install it configures PATH and completions
for Bash, Zsh or Fish. Open a new terminal and sign in with
`pock login https://<your-host>:8443`.

Pass options after `sh -s --`. Use `--tag TAG` for a particular release,
`--cli-only` to skip the app, `--no-open` to leave it closed, or `--bin-dir DIR`
to change the CLI destination. For an offline install, put the assets for your
platform and their matching `.sha256` files in one directory and run
`sh install-client.sh --local-dir DIR`.

`pock client install --binary ./pock` installs a local release binary
under `~/.local/bin` by default. PATH integration, completions, the per-user daemon,
local sharing, the current CLI Skill and the macOS app have separate install
options. Use `pock client install --help` for the options. The daemon's
login startup uses the macOS user LaunchAgent or Linux user systemd service.
`pock client update --binary ./pock` keeps prior installation selections.
`--sha256` verifies the CLI against a separately supplied release digest.

# Sandbox Platform on macOS

## Terminal onboarding

Run `sandboxctl` in an interactive terminal, or explicitly run `sandboxctl shell`. The shell shows a short welcome and current workspaces and snapshots. Type the same commands as in the one-shot CLI, omitting `sandboxctl`. Tab completes an unambiguous command or option. Up and Down recall commands for the current session. Type `exit` or press Ctrl+D to leave.

On first launch, choose whether to sign in. The interactive `sandboxctl login` opens browser device approval and saves it to the selected profile. A named profile can be selected with `--profile NAME`. The first-run prompt saves the profile without adding OpenSSH aliases. Run `sandboxctl login` directly to install the aliases described in the [CLI workflows](../../cmd/sandboxctl/USAGE.md).

Type `machines create` or `machine new` in the shell to choose a registered template and name. An explicit `machines create NAME --template TEMPLATE` runs through the same command tree. Commands such as `ssh` and `exec --tty` receive the terminal directly once launched. Bare non-interactive and `--json` invocations display help. Existing pipeline login with `login --token-stdin` and one-shot JSON commands still use their existing contract.

Press any key during the welcome to skip it. For a static welcome use `--no-animation` or `SANDBOXCTL_REDUCE_MOTION=1`. The CLI also checks the macOS Reduce Motion preference if it is available. Narrow and dumb terminals get a static welcome.

## Menu bar

The [client installer](../../cmd/sandboxctl/USAGE.md#client-installation) installs the CLI and the menu bar app together on macOS 13 or newer. To build from source with Go and Xcode Command Line Tools, run the following from the repository root.

```sh
packaging/macos/build.sh
open ".build/macos/Sandbox Menu.app"
```

Once Launch Services recognizes the app, `sandboxctl --profile NAME menubar` opens it with that profile. The app uses its bundled CLI and shares the selected profile, server origin, and configured CA with the command line.

The native menu bar panel fits the current machine list up to a scrollable maximum. Each row shows the machine’s location or node badge, CPU, memory, and power state. Hover over a row for terminal, browser, or start controls. Open **⋯** for all actions, including fork, snapshot, and power controls. Remove, Stop, and Reboot ask for confirmation above the list. **New machine** defaults to 2 vCPUs and 2 GiB. The other presets offer 1 vCPU with 0.5 or 1 GiB, 4 vCPUs with 4 or 8 GiB, and 8 vCPUs with 16 GiB. System templates select a runtime that supports System boot. Leaving the name blank generates a two-word name.

When signed out, paste a Pair Code or a copied `sandboxctl pair` command from the Web Console and click **Pair**. Pair Codes require a bundled CLI with the `pair` command. Entering a server URL starts browser device approval in your preferred terminal. The account dropdown also offers browser sign-in, saved profiles, and sign-out.

**Settings** offers Ghostty 1.3+, iTerm2, Terminal, and a custom executable. Sandbox Menu starts Ghostty or iTerm2 with the sandbox command. When the app is already running, Sandbox Menu uses AppleScript to create and focus a new window. macOS may ask for permission to control it. If access was denied, open **System Settings › Privacy & Security › Automation** and enable access for Sandbox Menu. Terminal opens the launcher file directly. If a selected terminal is missing or unavailable, Sandbox Menu can offer a one-time open in Terminal. [Ghostty AppleScript](https://ghostty.org/docs/features/applescript), [iTerm2 AppleScript](https://iterm2.com/documentation-scripting.html)

For **Custom**, enter the absolute executable path and one argument per line. Use `{script}` on its own line where the launcher expects the path to the executable shell script. For example, use the path to a terminal’s command-line launcher as the executable, followed by that terminal’s command separator and `{script}` on separate lines. The executable receives each argument separately.

The gear opens **Sandbox Menu Settings**, where you can pair, sign in, and sign out. Under **Menu bar**, choose whether to show the running count beside the icon or hide the icon entirely. Reopen the running Sandbox Menu.app to restore the icon. **Launch at login** registers the app with macOS through `SMAppService.mainApp`. If approval is pending, use the link to **Login Items & Extensions** in System Settings.

Start or stop the background sync daemon in Settings. **Devices…** shows connected, offline, and default devices, SSH alias sync, managed OpenSSH Include installation, local bridge controls, and clipboard image sharing. The red power button quits the menu app. The daemon can continue running independently.

The build produces an ad hoc signed universal development bundle for Apple Silicon and Intel. Set `SANDBOX_MENU_SIGN_IDENTITY` to a local Developer ID Application signing identity for distribution signing. The build script checks the app and nested CLI signatures. The GitHub Actions macOS workflow compiles, verifies its ad hoc signing, and archives an Apple Silicon development bundle for relevant pull-request changes or a manual run. Developer ID signing, notarization, and interaction on an installed Mac are separate checks. [Apple bundle layout](https://developer.apple.com/documentation/bundleresources/placing-content-in-a-bundle), [Apple distribution signing](https://developer.apple.com/documentation/xcode/creating-distribution-signed-code-for-the-mac)

Set `SANDBOX_MENU_ARCH=arm64` or `SANDBOX_MENU_ARCH=x86_64` to select the target architecture for the app and its bundled CLI. The client release workflow builds both archives. For manual backfills of tags that predate this workflow, it builds the client from the selected workflow revision and records both commits in the run summary.

The portable macOS and Linux clients contain the remote management commands. The Linux server build with CGO enabled also includes local server administration, diagnostics and upgrade commands.

## Prototype branding and reference sources

The terminal welcome and menu icon both support an optional brand directory. Set `SANDBOXCTL_BRAND_DIR`, or use the `brand` subdirectory of the CLI config directory. The default macOS location is `~/Library/Application Support/sandboxctl/brand`. Put the following authorized resources there.

| File | Accepted content |
| --- | --- |
| `terminal.txt` | A terminal wordmark mask with spaces and `#`, rendered as full blocks. A maximum of eight rows and 80 columns fits the banner. |
| `menu-icon.png` | A transparent glyph for the macOS status item, rendered as a template image at 16 points. |

The terminal displays the Sandbox Platform name with a center-out reveal. It runs for about 0.6 seconds, close to the welcome cadence observed in Boxd's public installer. The menu uses Apple's shipping-box symbol. [Official installer](https://boxd.sh/downloads/install.sh)

| Reference | What it provided |
| --- | --- |
| [Boxd CLI & REPL](https://boxd.sh/features/cli) and [installation guide](https://docs.boxd.sh/cli/installation) | Bare-command REPL, workspace and snapshot inventory, one-shot command completion, and the installation recording. |
| [Boxd menu bar guide](https://docs.boxd.sh/guides/menu-bar) | Original menu-bar recording, machine status and actions, and shared login behavior. |
| [Official favicon](https://boxd.sh/favicon.svg), [docs wordmark](https://mintcdn.com/azin/psRZbQh2QwMUVL3U/images/logo-with-text-dark.svg), and [installer](https://boxd.sh/downloads/install.sh) | Boxd's public icon, graphical wordmark, and the original five-row terminal mask inside the install script. No asset reuse license was found. |
| [Boxd public repositories](https://github.com/boxd-sh), [MIT SDK](https://github.com/boxd-sh/sdk/blob/main/LICENSE), and [self-host installer license](https://github.com/boxd-sh/self-host/blob/main/LICENSE) | The MIT SDK and Apache-2.0 installer target other Boxd interfaces. The CLI, menu app and brand assets were outside the public source trees reviewed. Boxd lists [separate binary terms](https://github.com/boxd-sh/self-host/blob/main/LICENSE-BINARIES.md). |
| Local `docs/SMOLVM_PHASE2_POLISH_PACKAGE_2026-11-26.zip` | The backend CLI product report, captured command documentation, self-host licensing notes, and frontend reference materials. The archive contained console captures and CLI observations. The installer and menu recordings were sourced from the official references above. |

The workspace build evidence directory holds the official downloads, extracted terminal mask, and provenance as research references. The local prototype uses the Sandbox Platform branding and supports replacement assets through the brand directory.

# Sandbox Platform on macOS

## Terminal onboarding

Run `sandboxctl` in an interactive terminal, or explicitly run `sandboxctl shell`. The shell shows a short welcome and current workspaces and snapshots. Type the same commands as in the one-shot CLI, omitting `sandboxctl`. Tab completes an unambiguous command or option. Up and Down recall commands for the current session. Type `exit` or press Ctrl+D to leave.

On first launch, choose whether to sign in. The interactive `sandboxctl login` opens browser device approval and saves it to the selected profile. A named profile can be selected with `--profile NAME`. The first-run prompt saves the profile without adding OpenSSH aliases. Run `sandboxctl login` directly to install the aliases described in the [CLI workflows](../../cmd/sandboxctl/USAGE.md).

Type `machines create` or `machine new` in the shell to choose a registered template and name. An explicit `machines create NAME --template TEMPLATE` runs through the same command tree. Commands such as `ssh` and `exec --tty` receive the terminal directly once launched. Bare non-interactive and `--json` invocations display help. Existing pipeline login with `login --token-stdin` and one-shot JSON commands still use their existing contract.

Press any key during the welcome to skip it. For a static welcome use `--no-animation` or `SANDBOXCTL_REDUCE_MOTION=1`. The CLI also checks the macOS Reduce Motion preference if it is available. Narrow and dumb terminals get a static welcome.

## Menu bar

Sandbox Menu.app requires **macOS 26.0 or later** on Apple Silicon or Intel. The client installer installs the app alongside the CLI. To build it, use a Mac running macOS 26 or later, Go, and Xcode 26 or Command Line Tools with the macOS 26 SDK. Run the following from the repository root. [Client installation](../../cmd/sandboxctl/USAGE.md#client-installation)

```sh
packaging/macos/build.sh
open ".build/macos/Sandbox Menu.app"
```

Once Launch Services recognizes the app, `sandboxctl --profile NAME menubar` opens it with that profile. The app uses its bundled CLI and shares the selected profile, server origin, and configured CA with the command line.

The popover sizes to the machine list and scrolls for larger inventories. With five or more machines, filter by name or power state. Each row shows the location or runtime badge, CPU, memory and status. Hover or use keyboard focus for terminal, browser, Start and Wake shortcuts. The **⋯** menu and right-click menu offer the same actions. Remove, Stop and Reboot require inline confirmation.

**New machine** suggests an available name and defaults to 2 vCPUs and 2 GiB. Six presets range from 1 vCPU with 0.5 GiB to 8 vCPUs with 16 GiB. With **Automatic** selected, the bundled CLI chooses the latest usable template in the server's preferred boot mode, just as it does for `sandboxctl new`. You can also choose a specific template version. The CLI handles System runtime placement and instant start when a warm machine is available. Select the **Connect in … after creation** checkbox to launch your preferred terminal once the CLI confirms the new machine.

When signed out, paste a Pair Code or a copied `sandboxctl pair` command from the Web Console and click **Pair**. Pair Codes require a bundled CLI with the `pair` command. Entering a server URL starts browser device approval in your preferred terminal. The account dropdown also offers browser sign-in, saved profiles, and sign-out.

**Settings** offers Ghostty 1.3+, iTerm2, Terminal, and a custom executable. Sandbox Menu starts Ghostty or iTerm2 with the sandbox command. When the app is already running, Sandbox Menu uses AppleScript to create and focus a new window. macOS may ask for permission to control it. If access was denied, open **System Settings › Privacy & Security › Automation** and enable access for Sandbox Menu. Terminal opens the launcher file directly. If a selected terminal is missing or unavailable, Sandbox Menu can offer a one-time open in Terminal. [Ghostty AppleScript](https://ghostty.org/docs/features/applescript), [iTerm2 AppleScript](https://iterm2.com/documentation-scripting.html)

For **Custom launcher**, enter the absolute executable path and one argument per line. Use `{script}` on its own line where the launcher expects the path to the executable shell script. For example, use the path to a terminal’s command-line launcher as the executable, followed by that terminal’s command separator and `{script}` on separate lines. The executable receives each argument separately.

The gear opens **Sandbox Menu Settings**, where you can pair, sign in, and sign out. Under **Menu bar**, choose whether to show the running count beside the icon or hide the icon entirely. Reopen the running Sandbox Menu.app to restore the icon. **Launch at login** registers the app with macOS through `SMAppService.mainApp`. If approval is pending, use the link to **Login Items & Extensions** in System Settings.

Start or stop the background sync daemon in Settings. **Devices…** shows device availability and the server-selected default. From there you can revoke a device, enable or disable this Mac’s local bridge or SSH alias sync, install the managed OpenSSH Include and explicitly share a clipboard image. Re-pair a revoked device to authorize it again. The power button quits the menu app. The daemon can continue running independently.

Enable **Share Dedicated Chrome** in Settings to allow an authorized Guest
to connect through Playwright. Chrome uses a separate profile for the paired
device. Turn off **Share Dedicated Chrome** to close its access.


### How the app is organized

| Source | Responsibility |
| --- | --- |
| `SandboxMenuApp.swift` | The application delegate owns the variable-length AppKit status item, transient popover, titled Settings window and refresh timer. The popover sizes to its SwiftUI content. The application retains the delegate throughout the run loop. |
| `MenuStore.swift`, `MenuModels.swift` | A main-actor `@Observable` store holds the selected profile, inventory, commands, navigation, feedback and preferences. Refreshes carry a generation so a late result cannot replace a newer profile or command. |
| `MenuPanelView.swift`, `MachineRowView.swift`, `MenuForms.swift`, `InlineFeedback.swift`, `SettingsView.swift` | SwiftUI renders the popover in the system appearance, shares forms and inline messages between surfaces, and binds Settings controls to the store in a grouped form. |
| `CLI.swift`, `CLIModels.swift` | The process adapter invokes `Contents/Helpers/sandboxctl` and decodes its JSON. Profile reads, paginated lists and machine mutations run off the main actor. |
| `Terminal.swift`, `LoginItem.swift` | Terminal launchers and macOS login item registration. |

The status button displays a template image independently of popover presentation. `withObservationTracking` observes its visibility and running count. Reopening the app or posting `org.smolvm.sandbox-menu.show` restores a hidden icon. The corresponding `org.smolvm.sandbox-menu.hide` notification hides it.

### Building a bundle

Run `packaging/macos/build.sh [output_dir]` to produce an ad hoc signed universal bundle for Apple Silicon and Intel. The app and the host icon generator compile with `-swift-version 5 -strict-concurrency=complete -warnings-as-errors`. Set `DEEPFORK_RELEASE_TAG` to stamp the app and its bundled CLI with a release version. Set `SANDBOX_MENU_SIGN_IDENTITY` to a local Developer ID Application signing identity for distribution signing. The build script checks the app and nested CLI signatures. The GitHub Actions macOS workflow compiles, verifies its ad hoc signing, and archives an Apple Silicon development bundle for relevant pull-request changes or a manual run. Developer ID signing, notarization, and interaction on an installed Mac are separate checks. [Apple bundle layout](https://developer.apple.com/documentation/bundleresources/placing-content-in-a-bundle), [Apple distribution signing](https://developer.apple.com/documentation/xcode/creating-distribution-signed-code-for-the-mac)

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

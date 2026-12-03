import AppKit

struct MenuSettings {
    let cli: CLI
    let profile: String
    let menuIcon: URL

    init() throws {
        var options: [String: String] = [:]
        let args = Array(CommandLine.arguments.dropFirst())
        var index = 0
        while index < args.count {
            if ["--profile", "--config-dir", "--brand-dir"].contains(args[index]), index + 1 < args.count {
                options[args[index]] = args[index + 1]
                index += 2
            } else {
                index += 1
            }
        }
        let cli = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/sandboxctl")
        guard FileManager.default.isExecutableFile(atPath: cli.path) else {
            throw CLIError(message: "Sandbox Menu.app is missing its sandboxctl executable.")
        }
        let environment = ProcessInfo.processInfo.environment
        let defaultConfig = try FileManager.default.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                                        appropriateFor: nil, create: false).appendingPathComponent("sandboxctl")
        let config = (options["--config-dir"] ?? environment["SANDBOXCTL_CONFIG_DIR"])
            .map { URL(fileURLWithPath: $0) } ?? defaultConfig
        let brand = (options["--brand-dir"] ?? environment["SANDBOXCTL_BRAND_DIR"])
            .map { URL(fileURLWithPath: $0) } ?? config.appendingPathComponent("brand")
        profile = options["--profile"] ?? environment["SANDBOX_PROFILE"] ?? "default"
        self.cli = CLI(executable: cli, options: ["--profile", profile, "--config-dir", config.path])
        menuIcon = brand.appendingPathComponent("menu-icon.png")
    }
}

@MainActor
final class SandboxMenu: NSObject, NSApplicationDelegate, NSSearchFieldDelegate {
    private enum Page {
        case workspaces
        case create([Template], URL)
        case power(PowerAction, URL)
        case settings
        case devices(DeviceList)
    }

    private struct PowerAction {
        let machine: Machine
        let title: String
        let verb: String
        let detail: String
        var extra: [String] = []
        var enabled = true
    }

    private struct Inventory {
        let daemon: Result<DaemonStatus, Error>
        let profile: Result<Profile, Error>
        let machines: Result<[Machine], Error>
    }

    private let settings: MenuSettings
    private let defaults = UserDefaults.standard
    private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let popover = NSPopover()
    private let worker = DispatchQueue(label: "org.smolvm.sandbox-menu.cli", qos: .userInitiated)
    private let terminalLauncher = TerminalLauncher()
    private let search = NSSearchField(frame: .zero)
    private let machineList = ScrollColumn()
    private lazy var dashboard = MenuPopover { [weak self] in self?.refreshFromButton() }
    private lazy var newWorkspace = ActionButton("New Workspace", symbol: "plus") { [weak self] _ in self?.loadTemplates() }
    private var timer: Timer?
    private var page = Page.workspaces
    private var profile: Profile?
    private var machines: [Machine] = []
    private var daemonStatus: DaemonStatus?
    private var daemonProblem: String?
    private var inventoryProblem: String?
    private var busy: String?
    private var feedback: String?
    private var terminalProgress: String?
    private var lastRefresh = Date.distantPast

    private var terminalChoice: TerminalChoice {
        get { TerminalChoice(rawValue: defaults.string(forKey: "terminalChoice") ?? "") ?? .terminal }
        set { defaults.set(newValue.rawValue, forKey: "terminalChoice") }
    }

    private var customTerminal: CustomTerminal {
        CustomTerminal(executable: defaults.string(forKey: "customTerminalExecutable") ?? "",
                       arguments: defaults.stringArray(forKey: "customTerminalArguments") ?? [CustomTerminal.scriptArgument])
    }

    init(settings: MenuSettings) {
        self.settings = settings
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        popover.behavior = .transient
        popover.contentViewController = dashboard
        popover.contentSize = MenuPopover.contentSize
        let icon = NSImage(contentsOf: settings.menuIcon)
        icon?.size = NSSize(width: 16, height: 16)
        icon?.isTemplate = true
        item.button?.image = icon ?? NSImage(systemSymbolName: "shippingbox", accessibilityDescription: "Sandbox Platform")
        item.button?.setAccessibilityLabel("Sandbox Platform")
        item.button?.imagePosition = .imageLeading
        item.button?.target = self
        item.button?.action = #selector(togglePopover)

        search.placeholderString = "Search workspaces"
        search.setAccessibilityLabel("Search workspaces")
        search.delegate = self
        renderPage()
        let timer = Timer(timeInterval: 20, repeats: true) { [weak self] _ in
            DispatchQueue.main.async {
                guard let self, self.popover.isShown, case .workspaces = self.page else { return }
                self.refresh()
            }
        }
        self.timer = timer
        RunLoop.main.add(timer, forMode: .common)
        refresh()
    }

    func applicationWillTerminate(_ notification: Notification) {
        timer?.invalidate()
    }

    func controlTextDidChange(_ notification: Notification) {
        if let field = notification.object as? NSSearchField, field === search { updateMachines() }
    }

    @objc private func togglePopover() {
        if popover.isShown {
            popover.performClose(self)
            return
        }
        guard let button = item.button else { return }
        popover.show(relativeTo: button.bounds, of: button, preferredEdge: .minY)
        if case .workspaces = page {
            dashboard.view.window?.makeFirstResponder(search)
            if Date().timeIntervalSince(lastRefresh) > 4 { refresh() }
        }
    }

    private func refreshFromButton() {
        feedback = nil
        refresh()
    }

    private func refresh() {
        perform("Refreshing…", preservingFeedback: true, work: { cli in
            let daemon = Result { try cli.daemon(["status"]) }
            let profile: Result<Profile, Error>
            switch daemon {
            case .success(let status): profile = .success(status.identity)
            case .failure: profile = Result { try cli.read(["profile", "status"]) }
            }
            let machines = Result {
                let selected = try profile.get()
                guard selected.saved, let origin = selected.origin else { return [Machine]() }
                return try cli.list(["machines", "list"], at: origin) as [Machine]
            }
            return Inventory(daemon: daemon, profile: profile, machines: machines)
        }, done: { result in
            guard case .success(let inventory) = result else { return }
            self.lastRefresh = Date()
            self.daemonStatus = try? inventory.daemon.get()
            self.daemonProblem = nil
            if case .failure(let error) = inventory.daemon {
                self.daemonProblem = error.localizedDescription
            }

            let previousProfile = self.profile
            self.profile = try? inventory.profile.get()
            let previousMachines = self.machines
            switch inventory.machines {
            case .success(let values):
                self.inventoryProblem = nil
                self.machines = values.sorted {
                    $0.name.localizedStandardCompare($1.name) == .orderedAscending
                }
            case .failure(let error):
                self.inventoryProblem = error.localizedDescription
                if self.profile != previousProfile { self.machines = [] }
            }

            switch self.page {
            case .workspaces:
                if self.profile != previousProfile || self.machines != previousMachines || self.machines.isEmpty {
                    self.updateMachines(preservingScroll: true)
                }
            case .settings:
                self.renderPage()
            default:
                break
            }
        })
    }

    private func updateChrome() {
        let count = profile?.saved == true && inventoryProblem == nil
            ? machines.filter { $0.powerState == "running" }.count : nil
        item.button?.title = count.map { $0 > 0 ? String($0) : "" } ?? ""
        item.button?.toolTip = count.map { "\($0) running workspaces" } ?? "Sandbox Platform"
        let daemon = daemonStatus?.description ?? (daemonProblem == nil ? "Checking daemon…" : "Daemon status unavailable")
        dashboard.updateHeader(profile: profile?.profile ?? settings.profile, origin: profile?.origin,
                               daemon: daemon, count: count, busy: busy != nil)
        let connectionProblem = inventoryProblem == nil ? nil : (machines.isEmpty
            ? "Couldn’t load workspaces." : "Workspace list is out of date.")
        let progress = terminalProgress ?? busy
        dashboard.updateNotice(progress ?? feedback ?? connectionProblem,
                               isError: progress == nil && feedback == nil && inventoryProblem != nil)
        newWorkspace.isEnabled = busy == nil && profile?.saved == true && inventoryProblem == nil
        if progress == nil, feedback == nil, inventoryProblem != nil {
            dashboard.setNoticeAction { [weak self] in self?.showInventoryProblem() }
        } else {
            dashboard.setNoticeAction(nil)
        }
    }

    private func renderPage() {
        switch page {
        case .workspaces:
            updateMachines()
            let settingsButton = ActionButton("Settings", symbol: "gearshape") { [weak self] _ in self?.show(.settings) }
            let hide = ActionButton("Hide") { _ in NSApp.terminate(nil) }
            hide.toolTip = "Hide Sandbox Menu. Reopen with sandboxctl menubar."
            dashboard.setPage(body: column([search, machineList], spacing: 8),
                              footer: row([newWorkspace, filler(), settingsButton, hide]))
        case .create(let templates, let origin):
            renderCreate(templates, at: origin)
        case .power(let action, let origin):
            renderPower(action, at: origin)
        case .settings:
            renderSettings()
        case .devices(let devices):
            renderDevices(devices)
        }
        updateChrome()
    }

    private func show(_ page: Page) {
        self.page = page
        renderPage()
    }

    private func updateMachines(preservingScroll: Bool = false) {
        let searchText = search.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let matches = machines.filter {
            searchText.isEmpty || $0.name.localizedStandardContains(searchText)
                || $0.machineId.localizedStandardContains(searchText)
        }
        if matches.isEmpty {
            var rows: [NSView] = []
            if profile?.saved == true {
                let message: String
                if inventoryProblem != nil { message = "Workspaces are unavailable." }
                else if machines.isEmpty { message = "No workspaces yet." }
                else { message = "No matching workspaces." }
                rows.append(label(message, color: .secondaryLabelColor))
            } else {
                rows.append(label(profile == nil ? "Checking profile…" : "Sign in to this profile to see your workspaces.",
                                  color: .secondaryLabelColor, wrapping: true))
                if profile != nil {
                    rows.append(row([ActionButton("Sign In", symbol: "person.crop.circle") { [weak self] _ in
                        self?.signIn()
                    }, filler()]))
                }
            }
            machineList.replaceRows(rows, preservingScroll: preservingScroll)
            return
        }
        machineList.replaceRows(matches.map(makeRow), preservingScroll: preservingScroll)
    }

    private func makeRow(_ machine: Machine) -> NSView {
        let connect = ActionButton("Connect") { [weak self] _ in
            guard let self, let origin = self.profile?.origin else { return }
            self.openTerminal(machine.terminalArguments, at: origin, subject: machine.name)
        }
        connect.isEnabled = machine.canConnect
        connect.setAccessibilityLabel("Connect to \(machine.name)")
        let open = ActionButton("Open") { [weak self] _ in self?.openConsole(machine) }
        open.toolTip = "Open in Console"
        open.setAccessibilityLabel("Open \(machine.name) in Console")
        let overflow = ActionButton("", symbol: "ellipsis") { [weak self] button in self?.showActions(machine, from: button) }
        overflow.toolTip = "More workspace actions"
        overflow.setAccessibilityLabel("More actions for \(machine.name)")
        return WorkspaceRow(machine, actions: [connect, open, overflow])
    }

    private func showActions(_ machine: Machine, from button: NSButton) {
        let menu = NSMenu()
        menu.autoenablesItems = false
        let website = NSMenuItem(title: "Open Website", action: #selector(openWebsite(_:)), keyEquivalent: "")
        website.target = self
        website.representedObject = machine.website
        website.isEnabled = machine.website != nil
        menu.addItem(website)

        let actions = powerActions(for: machine)
        if !actions.isEmpty { menu.addItem(.separator()) }
        for action in actions {
            let item = NSMenuItem(title: action.title, action: #selector(confirmPower(_:)), keyEquivalent: "")
            item.target = self
            item.representedObject = action
            item.isEnabled = action.enabled && busy == nil && inventoryProblem == nil
            menu.addItem(item)
        }
        menu.popUp(positioning: nil, at: .zero, in: button)
    }

    private func powerActions(for machine: Machine) -> [PowerAction] {
        guard !machine.operationInProgress else { return [] }
        let stop = PowerAction(machine: machine, title: "Stop", verb: "stop",
                               detail: "The workspace will shut down and in-memory work may be lost.")
        let hibernate = PowerAction(machine: machine, title: "Hibernate", verb: "hibernate",
                                    detail: "Save execution state and release the running VM.",
                                    enabled: machine.supports("state.hibernate"))
        switch machine.powerState {
        case "running":
            return [PowerAction(machine: machine, title: "Standby", verb: "standby",
                                detail: "Pause the workspace and keep its live state on the host.",
                                enabled: machine.supports("lifecycle.standby")), hibernate, stop]
        case "standby":
            return [PowerAction(machine: machine, title: "Wake", verb: "wake-full",
                                detail: "Resume the workspace from standby.", extra: ["--from", "standby"],
                                enabled: machine.supports("lifecycle.standby_wake")), hibernate, stop]
        case "hibernated":
            return [PowerAction(machine: machine, title: "Wake", verb: "wake-full",
                                detail: "Restore the workspace from its hibernated state.", extra: ["--from", "hibernated"]), stop]
        case "stopped":
            return [PowerAction(machine: machine, title: "Start", verb: "cold-start", detail: "Start the workspace.")]
        default:
            return []
        }
    }

    @objc private func openWebsite(_ sender: NSMenuItem) {
        guard let website = sender.representedObject as? URL else { return }
        open(website, title: "Couldn’t Open Website")
    }

    private func openConsole(_ machine: Machine) {
        guard let origin = profile?.origin, var url = URLComponents(url: origin, resolvingAgainstBaseURL: false) else { return }
        url.path = "/"
        url.fragment = "/machines/" + machine.machineId
        if let target = url.url { open(target, title: "Couldn’t Open \(machine.name)") }
    }

    private func open(_ url: URL, title: String) {
        if NSWorkspace.shared.open(url) { popover.performClose(self) }
        else { showAlert(title, url.absoluteString) }
    }

    private func loadTemplates() {
        guard let origin = profile?.origin else { return }
        perform("Loading templates…", work: { cli in
            try cli.list(["templates", "list"], at: origin) as [Template]
        }, done: { result in
            switch result {
            case .success(let templates):
                guard case .workspaces = self.page else { return }
                self.show(.create(templates, origin))
            case .failure(let error):
                self.showAlert("Couldn’t Load Templates", error.localizedDescription)
            }
        })
    }

    private func renderCreate(_ templates: [Template], at origin: URL) {
        let cancel = ActionButton("Cancel") { [weak self] _ in self?.show(.workspaces) }
        let title = label("New Workspace", size: 17, weight: .semibold)
        guard !templates.isEmpty else {
            dashboard.setPage(body: column([title, label("Register a template before creating a workspace."), NSView()]),
                              footer: row([cancel, filler()]))
            return
        }
        let name = NSTextField(string: "")
        name.placeholderString = "Workspace name"
        name.setAccessibilityLabel("Workspace name")
        let choice = NSPopUpButton(frame: .zero, pullsDown: false)
        choice.setAccessibilityLabel("Template")
        choice.addItems(withTitles: templates.map { "\($0.name) (\($0.templateId))" })
        let create = ActionButton("Create Workspace", symbol: "plus") { [weak self] _ in
            guard let self else { return }
            let value = name.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !value.isEmpty, templates.indices.contains(choice.indexOfSelectedItem) else {
                self.showAlert("Enter a Workspace Name", "A name and a template are required.")
                return
            }
            let template = templates[choice.indexOfSelectedItem]
            var command = ["machines", "create", "--template", template.templateId]
            if let mode = template.spec?.bootMode, ["system", "oci"].contains(mode) { command += ["--boot-mode", mode] }
            self.mutate(command + ["--", value], title: "Create \(value)", at: origin)
        }
        dashboard.setPage(body: column([title, label("Name", weight: .semibold), name,
                                        label("Template", weight: .semibold), choice, NSView()], spacing: 10),
                          footer: row([cancel, filler(), create]))
        dashboard.view.window?.makeFirstResponder(name)
    }

    @objc private func confirmPower(_ sender: NSMenuItem) {
        guard busy == nil, let action = sender.representedObject as? PowerAction, let origin = profile?.origin else { return }
        show(.power(action, origin))
    }

    private func renderPower(_ action: PowerAction, at origin: URL) {
        let cancel = ActionButton("Cancel") { [weak self] _ in self?.show(.workspaces) }
        let confirm = ActionButton(action.title) { [weak self] _ in
            var command = ["machines", action.verb] + action.extra
            if action.machine.bindingGeneration > 0 && action.machine.revision > 0 {
                command += ["--generation", String(action.machine.bindingGeneration), "--revision", String(action.machine.revision)]
            }
            self?.mutate(command + ["--", action.machine.machineId], title: "\(action.title) \(action.machine.name)", at: origin)
        }
        confirm.hasDestructiveAction = action.verb == "stop"
        dashboard.setPage(body: column([label("\(action.title) \(action.machine.name)?", size: 17, weight: .semibold, wrapping: true),
                                        label(action.detail, color: .secondaryLabelColor, wrapping: true), NSView()], spacing: 10),
                          footer: row([cancel, filler(), confirm]))
    }

    private func mutate(_ command: [String], title: String, at origin: URL) {
        guard busy == nil else { return }
        show(.workspaces)
        perform("\(title)…", work: { cli in
            try cli.run(["--strict-result"] + command, at: origin, timeout: 200)
        }, done: { result in
            switch result {
            case .success: self.feedback = "Completed · \(title)"
            case .failure(let error): self.showAlert(title, error.localizedDescription)
            }
            self.refresh()
        })
    }

    private func renderSettings() {
        let signedIn = profile?.saved == true
        let signIn = ActionButton(signedIn ? "Update Sign-In" : "Sign In", symbol: "person.crop.circle") { [weak self] _ in
            self?.signIn()
        }
        let settingsTitle = label("Settings", size: 17, weight: .semibold)
        var rows: [NSView] = [settingsTitle]
        if let device = profile?.deviceId {
            let identity = label("Device \(device)", color: .secondaryLabelColor)
            identity.toolTip = device
            rows.append(identity)
        }
        rows.append(row([signIn, filler()]))
        rows.append(separator())
        rows += terminalRows()
        rows += daemonRows()
        dashboard.setPage(body: ScrollColumn(rows), footer: backFooter(to: .workspaces))
    }

    private func daemonRows() -> [NSView] {
        let status = daemonStatus
        let power = ActionButton(status?.running == true ? "Stop Daemon" : "Start Daemon") { [weak self] _ in
            let stop = status?.running == true
            self?.changeDaemon([stop ? "stop" : "start"], title: stop ? "Stop Daemon" : "Start Daemon")
        }
        power.isEnabled = status != nil && (status?.running == true || profile?.saved == true)
        let ssh = ActionButton("Synchronize SSH aliases") { [weak self] button in
            self?.changeDaemon(["settings", "--ssh-sync=\(button.state == .on)"], title: "Update SSH Sync")
        }
        ssh.setButtonType(.switch)
        ssh.state = status?.sshSyncEnabled == true ? .on : .off
        ssh.isEnabled = status != nil
        let install = ActionButton("Install SSH Include") { [weak self] _ in self?.installSSHInclude() }
        install.isEnabled = profile?.saved == true

        let bridge = ActionButton("Enable local bridge") { [weak self] button in
            self?.changeDaemon(["settings", "--bridge=\(button.state == .on)"], title: "Update Local Bridge")
        }
        bridge.setButtonType(.switch)
        bridge.state = status?.bridgeEnabled == true ? .on : .off
        bridge.isEnabled = status != nil

        let devices = ActionButton("Devices") { [weak self] _ in self?.loadDevices() }
        devices.isEnabled = profile?.saved == true
        let clipboard = ActionButton("Share Clipboard Image") { [weak self] _ in self?.shareClipboard() }
        clipboard.isEnabled = status?.running == true && status?.bridgeEnabled == true

        var views: [NSView] = [
            separator(),
            row([label(status?.description ?? "Daemon status unavailable", weight: .semibold), filler(), power]),
            row([ssh, filler(), install]),
            row([bridge, filler(), devices, clipboard])
        ]
        if status?.bridgeEnabled == true, status?.running == true {
            views.append(label(status?.bridgeConnected == true ? "Local bridge connected" : "Local bridge waiting for connection",
                               color: .secondaryLabelColor))
        }
        if let date = status?.lastSshSyncAt {
            let aliases = status?.sshAliasCount.map { "\($0) aliases" }
            let detail = ["Last SSH sync \(displayTime(date))", aliases].compactMap { $0 }.joined(separator: " · ")
            views.append(label(detail, color: .secondaryLabelColor))
        }
        let problems = [daemonProblem, status?.platformError, status?.sshSyncError, status?.bridgeError].compactMap { $0 }
        if !problems.isEmpty {
            views.append(label(problems.joined(separator: "\n"), color: .systemRed, wrapping: true))
        }
        return views
    }

    private func terminalRows() -> [NSView] {
        let selector = NSPopUpButton(frame: .zero, pullsDown: false)
        selector.setAccessibilityLabel("Terminal")
        selector.addItems(withTitles: TerminalChoice.allCases.map(\.title))
        if let index = TerminalChoice.allCases.firstIndex(of: terminalChoice) { selector.selectItem(at: index) }
        selector.target = self
        selector.action = #selector(selectTerminal(_:))
        var views: [NSView] = [row([label("Terminal", weight: .semibold), filler(), selector])]
        if terminalChoice == .custom {
            let executable = NSTextField(string: customTerminal.executable)
            executable.placeholderString = "/absolute/path/to/terminal-launcher"
            executable.setAccessibilityLabel("Terminal launcher executable")
            let arguments = NSTextView()
            arguments.isRichText = false
            arguments.isAutomaticQuoteSubstitutionEnabled = false
            arguments.isAutomaticDashSubstitutionEnabled = false
            arguments.string = customTerminal.arguments.joined(separator: "\n")
            arguments.setAccessibilityLabel("Terminal launcher arguments")
            let editor = NSScrollView()
            editor.documentView = arguments
            editor.borderType = .bezelBorder
            editor.hasVerticalScroller = true
            editor.heightAnchor.constraint(equalToConstant: 60).isActive = true
            arguments.autoresizingMask = [.width]
            let save = ActionButton("Save Terminal") { [weak self] _ in
                self?.saveTerminal(path: executable.stringValue, lines: arguments.string)
            }
            views += [executable, label("Enter one argument per line. Include {script} on its own line.",
                                        color: .secondaryLabelColor, wrapping: true), editor, row([filler(), save])]
        } else {
            do { _ = try terminalChoice.application() }
            catch { views.append(label(error.localizedDescription, color: .systemRed, wrapping: true)) }
        }
        return views
    }

    @objc private func selectTerminal(_ sender: NSPopUpButton) {
        let index = sender.indexOfSelectedItem
        guard TerminalChoice.allCases.indices.contains(index) else { return }
        terminalChoice = TerminalChoice.allCases[index]
        renderPage()
    }

    private func saveTerminal(path: String, lines: String) {
        let custom = CustomTerminal(executable: path.trimmingCharacters(in: .whitespacesAndNewlines),
                                    arguments: lines.components(separatedBy: .newlines).filter { !$0.isEmpty })
        do {
            let executable = try custom.validatedURL()
            defaults.set(executable.path, forKey: "customTerminalExecutable")
            defaults.set(custom.arguments, forKey: "customTerminalArguments")
            feedback = "Custom terminal saved."
            updateChrome()
        } catch {
            showAlert("Couldn’t Save Terminal", error.localizedDescription)
        }
    }

    private func changeDaemon(_ command: [String], title: String) {
        perform("\(title)…", work: { cli in
            try cli.daemon(command)
        }, done: { result in
            switch result {
            case .success(let status):
                self.daemonStatus = status
                self.daemonProblem = nil
            case .failure(let error):
                self.showAlert(title, error.localizedDescription)
            }
            if case .settings = self.page { self.renderPage() }
        })
    }

    private func installSSHInclude() {
        perform("Installing SSH Include…", work: { cli in
            try cli.run(["ssh-config", "sync", "--install"], at: nil)
        }, done: { result in
            switch result {
            case .success: self.feedback = "Managed SSH Include installed."
            case .failure(let error): self.showAlert("Couldn’t Install SSH Include", error.localizedDescription)
            }
        })
    }

    private func loadDevices() {
        perform("Loading devices…", work: { cli in
            try cli.read(["local", "devices"]) as DeviceList
        }, done: { result in
            switch result {
            case .success(let devices):
                if case .settings = self.page { self.show(.devices(devices)) }
            case .failure(let error):
                self.showAlert("Couldn’t Load Devices", error.localizedDescription)
            }
        })
    }

    private func renderDevices(_ devices: DeviceList) {
        var rows: [NSView] = [label("Devices", size: 17, weight: .semibold)]
        for device in devices.devices ?? [] {
            let connection = !device.enabled ? "Disabled" : device.connected ? "Connected" : "Offline"
            let lastSeen = device.connected ? nil : device.lastSeenAt.map { "Seen \(displayTime($0))" }
            let detail = [connection, device.platform ?? "", device.deviceId == profile?.deviceId ? "This Mac" : "",
                          device.deviceId == devices.defaultDeviceId ? "Default" : "", lastSeen ?? ""]
                .filter { !$0.isEmpty }.joined(separator: " · ")
            let title = label(device.label.isEmpty ? device.deviceId : device.label, size: 13, weight: .semibold)
            title.toolTip = device.deviceId
            rows += [title, label(detail, color: .secondaryLabelColor), separator()]
        }
        if rows.count == 1 { rows.append(label("No devices are registered.")) }
        dashboard.setPage(body: ScrollColumn(rows), footer: backFooter(to: .settings))
    }

    private func displayTime(_ value: String) -> String {
        let parser = ISO8601DateFormatter()
        parser.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = parser.date(from: value) { return date.formatted(date: .abbreviated, time: .shortened) }
        parser.formatOptions = [.withInternetDateTime]
        return parser.date(from: value)?.formatted(date: .abbreviated, time: .shortened) ?? value
    }

    private func backFooter(to page: Page) -> NSView {
        row([ActionButton("Back", symbol: "chevron.left") { [weak self] _ in self?.show(page) }, filler()])
    }

    private func shareClipboard() {
        guard busy == nil, daemonStatus?.running == true, daemonStatus?.bridgeEnabled == true else { return }
        let board = NSPasteboard.general
        let png = board.data(forType: .png) ?? board.data(forType: .tiff)
            .flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
        guard let png else {
            showAlert("No Clipboard Image", "Copy an image or take a screenshot to the clipboard.")
            return
        }
        perform("Sharing clipboard image…", work: { cli in
            let manager = FileManager.default
            let folder = manager.temporaryDirectory.appendingPathComponent("sandbox-clipboard-" + UUID().uuidString)
            try manager.createDirectory(at: folder, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
            defer { try? manager.removeItem(at: folder) }
            let file = folder.appendingPathComponent("clipboard.png")
            try png.write(to: file)
            return try cli.run(["local", "clipboard", "publish", "--", file.path], at: nil)
        }, done: { result in
            switch result {
            case .success: self.feedback = "Clipboard image shared with the local bridge."
            case .failure(let error): self.showAlert("Couldn’t Share Clipboard Image", error.localizedDescription)
            }
        })
    }

    private func signIn() {
        openTerminal(["login", "--browser", "--no-ssh-config"], subject: "profile \(settings.profile)")
    }

    private func openTerminal(_ arguments: [String], at origin: URL? = nil, subject: String, in overrideChoice: TerminalChoice? = nil) {
        guard terminalProgress == nil else { return }
        let choice = overrideChoice ?? terminalChoice
        terminalProgress = "Opening \(choice.title)…"
        updateChrome()
        let command = settings.cli.terminalCommand(arguments, at: origin)
        terminalLauncher.open(choice, custom: customTerminal, command: command) { [weak self] result in
            guard let self else { return }
            self.terminalProgress = nil
            self.updateChrome()
            switch result {
            case .success: self.popover.performClose(self)
            case .failure(let error):
                let allowFallback = (error as? TerminalError)?.offerTerminal == true
                let retry: (() -> Void)? = allowFallback ? {
                    self.openTerminal(arguments, at: origin, subject: subject, in: .terminal)
                } : nil
                self.showAlert("Couldn’t Open \(choice.title) for \(subject)", error.localizedDescription, useTerminal: retry)
            }
        }
    }

    private func showInventoryProblem() {
        if let inventoryProblem { showAlert("Couldn’t Refresh Workspaces", inventoryProblem) }
    }

    private func perform<Value>(_ status: String, preservingFeedback: Bool = false,
                                work: @escaping (CLI) throws -> Value, done: @escaping (Result<Value, Error>) -> Void) {
        guard busy == nil else { return }
        if !preservingFeedback { feedback = nil }
        busy = status
        updateChrome()
        let cli = settings.cli
        worker.async {
            let result = Result { try work(cli) }
            DispatchQueue.main.async {
                self.busy = nil
                done(result)
                self.updateChrome()
            }
        }
    }

    private func showAlert(_ title: String, _ detail: String, useTerminal: (() -> Void)? = nil) {
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = detail
        alert.addButton(withTitle: "OK")
        if useTerminal != nil { alert.addButton(withTitle: "Open in Terminal") }
        NSApp.activate(ignoringOtherApps: true)
        if alert.runModal() == .alertSecondButtonReturn { useTerminal?() }
    }
}

MainActor.assumeIsolated {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    do {
        let delegate = SandboxMenu(settings: try MenuSettings())
        app.delegate = delegate
        withExtendedLifetime(delegate) { app.run() }
    } catch {
        let alert = NSAlert(error: error)
        app.activate(ignoringOtherApps: true)
        alert.runModal()
    }
}

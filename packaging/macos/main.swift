import AppKit

struct MenuSettings {
    let cli: CLI
    let profile: String
    let menuIcon: URL

    init() {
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
        let environment = ProcessInfo.processInfo.environment
        let defaultConfig = URL.applicationSupportDirectory.appendingPathComponent("sandboxctl")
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
final class SandboxMenu: NSObject, NSApplicationDelegate {
    private enum Page {
        case machines, pair, devices(DeviceList)
        case create([Template], URL)
        case fork(Machine, URL), snapshot(Machine, URL)
    }

    private struct Confirmation {
        let title: String
        let detail: String
        let symbol: String
        let buttonTitle: String
        let perform: () -> Void
    }

    private struct MachineAction {
        let machine: Machine
        let title: String
        let verb: String
        var extra: [String] = []
        var enabled = true
        var shortcut: String?
        var confirmation: (symbol: String, detail: String)?
    }

    let settings: MenuSettings
    let defaults = UserDefaults.standard
    private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let panel = MenuPanel()
    private let dashboard = MenuDashboard()
    private var preferences: SettingsController?
    private let worker = DispatchQueue(label: "org.smolvm.sandbox-menu.cli", qos: .userInitiated)
    private let terminalLauncher = TerminalLauncher()
    private let machineList = ScrollColumn()
    private let pairField = NSTextField(string: "")
    private lazy var accountButton = ActionButton("", symbol: "chevron.down", plain: true) { [weak self] button in
        self?.showAccount(from: button)
    }
    private let countLabel = label("", size: 12, color: .secondaryLabelColor)
    private let spinner = NSProgressIndicator()
    private lazy var refreshButton = iconButton("arrow.clockwise", "Refresh") { [weak self] _ in
        self?.feedback = nil
        self?.refresh()
    }
    private lazy var newMachine = ActionButton("New machine", symbol: "plus", plain: true) { [weak self] _ in
        self?.loadTemplates()
    }
    private lazy var console = ActionButton("Console", symbol: "arrow.up.right.square", plain: true) { [weak self] _ in
        if let origin = self?.profile?.origin { self?.open(origin, title: "Couldn’t Open Console") }
    }
    private var page = Page.machines
    private var pendingConfirmation: Confirmation?
    private var timer: Timer?
    private var lastRefresh = Date.distantPast
    private(set) var profile: Profile?
    private var machines: [Machine] = []
    private(set) var daemonStatus: DaemonStatus?
    private(set) var daemonProblem: String?
    private var inventoryProblem: String?
    private(set) var busy: String?
    private var isRefreshing = false
    private var machineMenuOpen = false
    private var machineListUpdatePending = false
    private var refreshID = 0
    private var feedback: String?
    private var feedbackTimer: Timer?
    private var terminalProgress: String?
    private let listHeight: NSLayoutConstraint

    var terminalChoice: TerminalChoice {
        get { TerminalChoice(rawValue: defaults.string(forKey: "terminalChoice") ?? "") ?? .terminal }
        set {
            defaults.set(newValue.rawValue, forKey: "terminalChoice")
            if case .machines = page { updateMachineList(preservingScroll: true) }
        }
    }
    var customTerminal: CustomTerminal {
        CustomTerminal(executable: defaults.string(forKey: "customTerminalExecutable") ?? "",
                       arguments: defaults.stringArray(forKey: "customTerminalArguments") ?? [CustomTerminal.scriptArgument])
    }
    var showsRunningCount: Bool {
        get { defaults.bool(forKey: "showRunningCount") }
        set {
            defaults.set(newValue, forKey: "showRunningCount")
            updateChrome()
            if newValue { refresh() }
        }
    }

    init(settings: MenuSettings) {
        self.settings = settings
        listHeight = machineList.heightAnchor.constraint(equalToConstant: 54)
        super.init()
        listHeight.isActive = true
        defaults.register(defaults: ["showRunningCount": true])
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        // A programmatic accessory app needs a responder-chain menu for editing shortcuts.
        let mainMenu = NSMenu()
        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        mainMenu.addItem(withTitle: "Edit", action: nil, keyEquivalent: "").submenu = edit
        NSApp.mainMenu = mainMenu

        panel.contentViewController = dashboard
        panel.dismissInlineCard = { [weak self] in self?.dismissInlineCard() ?? false }
        let notifications = DistributedNotificationCenter.default()
        notifications.addObserver(self, selector: #selector(showIcon(_:)), name: .init("org.smolvm.sandbox-menu.show"),
                                  object: nil, suspensionBehavior: .deliverImmediately)
        notifications.addObserver(self, selector: #selector(hideIcon(_:)), name: .init("org.smolvm.sandbox-menu.hide"),
                                  object: nil, suspensionBehavior: .deliverImmediately)
        let icon = NSImage(contentsOf: settings.menuIcon)
            ?? NSImage(systemSymbolName: "shippingbox.fill", accessibilityDescription: nil)
        icon?.size = NSSize(width: 16, height: 16)
        icon?.isTemplate = true
        item.button?.image = icon
        item.button?.imagePosition = .imageLeading
        item.button?.setAccessibilityLabel("Sandbox Menu")
        item.button?.target = self
        item.button?.action = #selector(togglePanel)
        item.button?.sendAction(on: .leftMouseDown)
        item.isVisible = !defaults.bool(forKey: "hideMenuBarIcon")

        accountButton.imagePosition = .imageTrailing
        accountButton.image = accountButton.image?.withSymbolConfiguration(.init(pointSize: 9, weight: .semibold))
        accountButton.contentTintColor = .labelColor
        accountButton.lineBreakMode = .byTruncatingTail
        accountButton.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        countLabel.setContentCompressionResistancePriority(.required, for: .horizontal)
        refreshButton.contentTintColor = .secondaryLabelColor
        spinner.style = .spinning
        spinner.controlSize = .small
        spinner.widthAnchor.constraint(equalToConstant: 20).isActive = true
        spinner.heightAnchor.constraint(equalToConstant: 20).isActive = true
        newMachine.font = .systemFont(ofSize: 12.5, weight: .medium)
        pairField.bezelStyle = .roundedBezel
        pairField.placeholderString = "dfp1_… or https://10.10.0.112:8443"
        pairField.setAccessibilityLabel("Pair Code or server URL")
        pairField.target = self
        pairField.action = #selector(submitConnection)
        renderPage()
        guard FileManager.default.isExecutableFile(atPath: settings.cli.executable.path) else {
            let detail = "Sandbox Menu.app is missing its sandboxctl executable. Reinstall the app to restore it."
            inventoryProblem = detail
            updateMachineList()
            showError("Couldn’t Start Sandbox Menu", detail)
            return
        }
        let timer = Timer(timeInterval: 20, target: self, selector: #selector(poll(_:)), userInfo: nil, repeats: true)
        self.timer = timer
        RunLoop.main.add(timer, forMode: .common)
        refresh()
    }

    func applicationWillTerminate(_ notification: Notification) {
        timer?.invalidate()
        feedbackTimer?.invalidate()
        panel.dismiss()
        DistributedNotificationCenter.default().removeObserver(self)
    }

    var menuBarIconVisible: Bool { item.isVisible }

    func setIconVisible(_ visible: Bool) {
        if !visible { panel.dismiss() }
        defaults.set(!visible, forKey: "hideMenuBarIcon")
        item.isVisible = visible
        preferences?.update()
    }

    @objc private func showIcon(_ note: Notification) { setIconVisible(true) }
    @objc private func hideIcon(_ note: Notification) { setIconVisible(false) }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        setIconVisible(true)
        return true
    }

    func applicationDidBecomeActive(_ notification: Notification) {
        preferences?.update()
    }

    @objc private func poll(_ timer: Timer) {
        if showsRunningCount || panel.isVisible || preferences?.window?.isVisible == true {
            refresh()
        }
    }

    @objc private func togglePanel() {
        if panel.isVisible {
            panel.dismiss()
            return
        }
        presentPanel()
        if Date().timeIntervalSince(lastRefresh) > 4 { refresh() }
    }

    private func presentPanel() {
        activateApp()
        panel.present(at: item.isVisible ? item.button : nil)
    }

    private func refresh() {
        guard !isRefreshing, busy == nil else { return }
        isRefreshing = true
        let id = refreshID
        let cli = settings.cli
        updateChrome()
        worker.async {
            let profile: Result<Profile, Error> = Result { try cli.read(["profile", "status"]) }
            let machines = Result {
                let selected = try profile.get()
                guard selected.saved, let origin = selected.origin else { return [Machine]() }
                return try cli.list(["machines", "list"], at: origin) as [Machine]
            }
            let daemon = Result { try cli.daemon(["status"]) }
            DispatchQueue.main.async { [weak self] in
                guard let self, self.refreshID == id else { return }
                self.isRefreshing = false
                self.lastRefresh = Date()
                self.daemonStatus = try? daemon.get()
                self.daemonProblem = nil
                if case .failure(let error) = daemon { self.daemonProblem = error.localizedDescription }

                let oldProfile = self.profile
                let oldMachines = self.machines
                let oldProblem = self.inventoryProblem
                self.profile = try? profile.get()
                switch machines {
                case .success(let values):
                    self.inventoryProblem = nil
                    self.machines = values.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
                case .failure(let error):
                    self.inventoryProblem = error.localizedDescription
                    if self.profile != oldProfile { self.machines = [] }
                }
                if self.profile != oldProfile {
                    self.pairField.stringValue = ""
                    self.show(.machines)
                } else if case .machines = self.page, self.profile?.saved != false,
                          self.machines != oldMachines || self.inventoryProblem != oldProblem {
                    self.updateMachineList(preservingScroll: true)
                }
                self.updateChrome()
            }
        }
    }

    private func updateChrome() {
        let signedIn = profile?.saved == true
        let count = machines.filter { $0.powerState == "running" }.count
        item.button?.title = signedIn && inventoryProblem == nil && showsRunningCount && count > 0 ? " \(count)" : ""
        item.button?.toolTip = signedIn ? "\(count) of \(machines.count) running" : "Sandbox Menu"
        let accountTitle = profile?.displayName ?? (isRefreshing ? "Checking account…" : "Account")
        accountButton.attributedTitle = NSAttributedString(string: accountTitle, attributes: [
            .foregroundColor: NSColor.labelColor, .font: NSFont.systemFont(ofSize: 13, weight: .bold)
        ])
        accountButton.toolTip = accountTitle
        countLabel.stringValue = "\(count) of \(machines.count) running"
        countLabel.isHidden = !signedIn || machines.isEmpty
        refreshButton.isHidden = isRefreshing
        refreshButton.isEnabled = busy == nil
        spinner.isHidden = !isRefreshing
        if isRefreshing { spinner.startAnimation(nil) } else { spinner.stopAnimation(nil) }
        newMachine.isEnabled = busy == nil && signedIn && inventoryProblem == nil
        console.isEnabled = profile?.origin != nil
        let problem = inventoryProblem.map { _ in machines.isEmpty ? "Couldn’t load machines." : "Machine list is out of date." }
        let message = terminalProgress ?? busy ?? feedback
        let detail: (() -> Void)? = message == nil && problem != nil ? { [weak self] in
            if let self, let problem = self.inventoryProblem { self.showError("Couldn’t Refresh Machines", problem) }
        } : nil
        dashboard.updateNotice(message ?? problem, isError: message == nil && problem != nil, details: detail, panel: panel)
        if preferences?.window?.isVisible == true { preferences?.update() }
    }

    private func renderPage() {
        switch page {
        case .machines:
            let brand = NSImageView()
            brand.image = item.button?.image
            brand.contentTintColor = .labelColor
            brand.widthAnchor.constraint(equalToConstant: 16).isActive = true
            brand.heightAnchor.constraint(equalToConstant: 16).isActive = true
            let header = bar([brand, accountButton, filler(), countLabel, refreshButton, spinner], height: 44)
            let gear = iconButton("gearshape", "Settings") { [weak self] _ in self?.openSettings() }
            for button in [newMachine, console, gear] {
                button.contentTintColor = NSColor.labelColor.withAlphaComponent(0.88)
            }
            let quit = iconButton("power", "Quit Sandbox Menu") { _ in NSApp.terminate(nil) }
            quit.contentTintColor = .systemRed
            let footer = bar([newMachine, filler(), console, gear, quit], height: 40, spacing: 10)
            if profile?.saved == false {
                dashboard.setPage(header: header, body: pairForm(), footer: footer)
            } else {
                updateMachineList()
                dashboard.setPage(header: header, body: machineList, footer: footer)
            }
        case .pair:
            dashboard.setPage(header: backHeader("Pair with Code"), body: pairForm(), footer: nil)
        case .create(let templates, let origin):
            renderCreate(templates, at: origin)
        case .fork(let machine, let origin):
            let base = "\(machine.name)-fork"
            let names = Set(machines.map(\.name))
            let suggested = base.utf8.count <= 255 && !names.contains(base) ? base : suggestedMachineName(excluding: names)
            let note = machine.usesKernelCoW
                ? "Creates an instant copy with Kernel CoW." : "Creates an independent copy of this machine."
            renderNameForm(header: backHeader("Fork \(machine.name)"), fieldTitle: "New name", suggestion: suggested,
                           note: note, submitTitle: "Fork machine") { [weak self] name in
                self?.mutate("Fork \(machine.name) as \(name)", at: origin) { cli in
                    try cli.changeMachine(machine, command: ["fork"], name: name, at: origin)
                }
            }
        case .snapshot(let machine, let origin):
            let date = DateFormatter()
            date.locale = Locale(identifier: "en_US_POSIX")
            date.dateFormat = "'snap-'yyyyMMdd-HHmm"
            renderNameForm(header: backHeader("Save snapshot", context: "of \(machine.name)"), fieldTitle: "Snapshot name",
                           suggestion: date.string(from: Date()), submitTitle: "Save snapshot") { [weak self] name in
                self?.mutate("Save snapshot \(name)", at: origin) { cli in
                    try cli.changeMachine(machine, command: ["snapshots", "save"], name: name, at: origin)
                }
            }
        case .devices(let devices):
            renderDevices(devices)
        }
        updateChrome()
    }

    private func show(_ page: Page) {
        pendingConfirmation = nil
        dashboard.setInlineCard(nil)
        self.page = page
        renderPage()
    }

    private func backHeader(_ title: String, context: String? = nil) -> NSView {
        let back = iconButton("chevron.left", "Back") { [weak self] _ in self?.show(.machines) }
        var items: [NSView] = [back, label(title, size: 13.5, weight: .bold)]
        if let context { items.append(label(context, size: 12, color: .secondaryLabelColor)) }
        items.append(filler())
        return bar(items, height: 44)
    }

    private func updateMachineList(preservingScroll: Bool = false) {
        if preservingScroll && machineMenuOpen {
            machineListUpdatePending = true
            return
        }
        machineListUpdatePending = false
        var rows: [NSView] = []
        if let origin = profile?.origin {
            rows = machines.map { makeMachineRow(for: $0, at: origin) }
        }
        if rows.isEmpty {
            let text = inventoryProblem != nil ? "Machines unavailable" : profile == nil ? "Checking profile…" : "No machines yet"
            rows.append(bar([label(text, color: .secondaryLabelColor), filler()], height: 54))
        }
        listHeight.constant = min(297, CGFloat(54 * rows.count))
        machineList.setRows(column(rows, spacing: 0), preservingScroll: preservingScroll)
    }

    private func showAccount(from button: NSButton) {
        let signedIn = profile?.saved == true
        let caption = signedIn ? "Signed in as \(profile?.accountName ?? settings.profile)" : "Not connected"
        let menu = NSMenu()
        menu.autoenablesItems = false
        menu.addItem(withTitle: caption, action: nil, keyEquivalent: "").isEnabled = false
        menu.addItem(.separator())
        menu.addItem(ActionMenuItem(signedIn ? "Pair Another Server…" : "Pair with Code…", enabled: busy == nil) { [weak self] in
            self?.showPair()
        })
        menu.addItem(ActionMenuItem(signedIn ? "Sign Out" : "Sign In in Browser…", enabled: busy == nil) { [weak self] in
            guard let self else { return }
            if signedIn { self.signOut() } else { self.signIn() }
        })
        menu.popUp(positioning: nil, at: .zero, in: button)
    }

    func showPair() {
        preferences?.window?.orderOut(nil)
        feedback = nil
        show(profile?.saved == false ? .machines : .pair)
        presentPanel()
        dashboard.view.window?.makeFirstResponder(pairField)
    }

    private func pairForm() -> NSView {
        let subtitle = label("Paste a Pair Code from your Web Console, or enter a server URL.",
                             size: 11.5, color: .secondaryLabelColor, wrapping: true)
        let connect = ActionButton("Connect") { [weak self] _ in self?.submitConnection() }
        connect.bezelColor = .controlAccentColor
        let helper = ActionButton("Open Console", plain: true) { [weak self] _ in
            guard let self else { return }
            let target = ConnectionInput.serverURL(self.pairField.stringValue) ?? self.profile?.origin
                ?? URL(string: "https://127.0.0.1:8443")
            if let target { self.open(target, title: "Couldn’t Open Console") }
        }
        return padded(column([subtitle, pairField, row([connect, helper, filler()])], spacing: 6), y: 10)
    }

    @objc private func submitConnection() {
        guard busy == nil else { return }
        do { connect(using: try ConnectionInput(pairField.stringValue)) }
        catch { showError("Connect to Server", error.localizedDescription) }
    }

    private func connect(using input: ConnectionInput) {
        switch input {
        case .server(let url):
            if let current = profile?.origin, profile?.saved == true, !sameOrigin(current, url) {
                confirmSwitch(to: input)
                return
            }
            openTerminal(["login", url.absoluteString, "--browser", "--no-ssh-config"], subject: "server sign-in")
        case .code(let code):
            perform("Pairing server…", work: { cli in try cli.pair(code) }, done: { result in
                switch result {
                case .success:
                    self.pairField.stringValue = ""
                    self.showFeedback("Server paired.")
                    self.show(.machines)
                case .failure(let error):
                    let detail = error.localizedDescription.replacingOccurrences(of: code, with: "[Pair Code]")
                    if self.profile?.saved == true && detail.contains("profile is bound to a different origin") {
                        self.confirmSwitch(to: input)
                    } else if detail.contains("unknown command") && detail.contains("pair") {
                        self.showError("Pair Codes Unavailable", "Enter your server URL to sign in through your browser with this version of sandboxctl.")
                    } else {
                        self.showError("Couldn’t Pair Server", detail)
                    }
                }
                self.refresh()
            })
        }
    }

    private func sameOrigin(_ lhs: URL, _ rhs: URL) -> Bool {
        func port(_ url: URL) -> Int { url.port ?? (url.scheme?.lowercased() == "https" ? 443 : 80) }
        return lhs.scheme?.lowercased() == rhs.scheme?.lowercased()
            && lhs.host?.lowercased() == rhs.host?.lowercased() && port(lhs) == port(rhs)
    }

    private func confirmSwitch(to input: ConnectionInput) {
        let detail = "Switching signs this Mac out of \(profile?.displayName ?? settings.profile) before connecting to the new server."
        confirm(Confirmation(title: "Switch servers?", detail: detail, symbol: "arrow.triangle.2.circlepath",
                             buttonTitle: "Sign Out & Connect") { [weak self] in self?.signOut(thenConnect: input) })
    }

    func signOut(thenConnect input: ConnectionInput? = nil) {
        perform("Signing out…", work: { cli in try cli.run(["logout"], at: nil) }, done: { result in
            switch result {
            case .success:
                self.profile = nil
                self.machines = []
                self.daemonStatus = nil
                self.inventoryProblem = nil
                self.pairField.stringValue = ""
                self.feedback = nil
                self.show(.machines)
                if let input { self.connect(using: input) }
            case .failure(let error): self.showError("Couldn’t Sign Out", error.localizedDescription)
            }
            self.refresh()
        })
    }

    func signIn() {
        openTerminal(["login", "--browser", "--no-ssh-config"], subject: "profile \(settings.profile)")
    }

    private func makeMachineRow(for machine: Machine, at origin: URL) -> MachineRow {
        let menu = NSMenu()
        menu.autoenablesItems = false
        var shortcuts: [NSButton] = []
        let actions = powerActions(for: machine)
        let canChange = !machine.operationInProgress && inventoryProblem == nil
        func addItem(_ title: String, symbol: String? = nil, shortcutTitle: String? = nil, enabled: Bool = true,
                     action: @escaping @MainActor @Sendable () -> Void) {
            menu.addItem(ActionMenuItem(title, enabled: enabled, action: action))
            if let symbol {
                let button = iconButton(symbol, shortcutTitle ?? title) { _ in action() }
                button.contentTintColor = .labelColor
                button.isEnabled = enabled
                shortcuts.append(button)
            }
        }
        func addAction(_ title: String, symbol: String? = nil, enabled: Bool = true,
                       action: @escaping @MainActor @Sendable (SandboxMenu) -> Void) {
            addItem(title, symbol: symbol, shortcutTitle: "\(title) · \(machine.name)",
                    enabled: enabled && canChange) { [weak self] in
                guard let self, self.busy == nil, self.profile?.origin == origin else { return }
                action(self)
            }
        }
        func addMachineAction(_ action: MachineAction) {
            addAction(action.title, symbol: action.shortcut, enabled: action.enabled) { menu in
                guard let prompt = action.confirmation else {
                    menu.runMachineAction(action, at: origin)
                    return
                }
                menu.confirm(Confirmation(title: "\(action.title) \(machine.name)?", detail: prompt.detail,
                                          symbol: prompt.symbol, buttonTitle: action.title) { [weak menu] in
                    menu?.runMachineAction(action, at: origin)
                })
            }
        }
        let running = machine.powerState == "running"
        let wake = actions.first { $0.verb == "wake-full" }
        addItem("Connect in \(terminalChoice.title)", symbol: running ? "terminal" : nil,
                enabled: machine.canConnect && (running || (wake?.enabled == true && canChange))) { [weak self] in
            if let wake { self?.runMachineAction(wake, at: origin, connectAfter: true) }
            else { self?.openTerminal(machine.terminalArguments, at: origin, subject: machine.name) }
        }
        let website = machine.website
        if let website {
            addItem("Open \(website.absoluteString)", symbol: running ? "safari" : nil) { [weak self] in
                self?.open(website, title: "Couldn’t Open Web App")
            }
        }
        if machine.hasDesktop {
            let desktop = machine.desktopURL(at: origin)
            addItem("Open desktop", enabled: running && desktop != nil) { [weak self] in
                if let desktop { self?.open(desktop, title: "Couldn’t Open Desktop") }
            }
        }
        let console = machine.consoleURL(at: origin)
        addItem("Open in console", symbol: running && website == nil ? "safari" : nil,
                enabled: console != nil) { [weak self] in
            if let console { self?.open(console, title: "Couldn’t Open Console") }
        }
        menu.addItem(.separator())
        if let url = website ?? console { addItem("Copy URL") { Self.copyToClipboard(url.absoluteString) } }
        addItem("Copy connect command") { Self.copyToClipboard(machine.connectCommand) }
        menu.addItem(.separator())
        addAction("Fork machine…", enabled: machine.canFork) { $0.show(.fork(machine, origin)) }
        addAction("Save snapshot…", enabled: machine.canSaveSnapshot) { $0.show(.snapshot(machine, origin)) }
        menu.addItem(.separator())
        for action in actions { addMachineAction(action) }
        let detail = "Permanently deletes \(machine.name) and its disk. This cannot be undone. Any snapshots you captured from it are kept."
        addMachineAction(MachineAction(machine: machine, title: "Remove", verb: "delete", enabled: machine.revision > 0,
                                       confirmation: ("trash", detail)))
        return MachineRow(machine, shortcuts: shortcuts) { [weak self] button in
            self?.showMachineMenu(menu, from: button)
        }
    }

    private func showMachineMenu(_ menu: NSMenu, from button: NSButton) {
        machineMenuOpen = true
        let bottom = button.isFlipped ? button.bounds.maxY : button.bounds.minY
        menu.popUp(positioning: nil, at: NSPoint(x: 0, y: bottom), in: button)
        machineMenuOpen = false
        if machineListUpdatePending, case .machines = page { updateMachineList(preservingScroll: true) }
    }

    private static func copyToClipboard(_ text: String) {
        let board = NSPasteboard.general
        board.clearContents()
        board.setString(text, forType: .string)
    }

    private func powerActions(for machine: Machine) -> [MachineAction] {
        let stop = MachineAction(machine: machine, title: "Stop", verb: "stop",
                                 confirmation: ("power", "The workspace will shut down and in-memory work may be lost."))
        switch machine.powerState {
        case "running":
            let pause = MachineAction(machine: machine, title: "Pause", verb: "standby",
                                      enabled: machine.supports("lifecycle.standby"))
            let hibernate = MachineAction(machine: machine, title: "Hibernate", verb: "hibernate",
                                          enabled: machine.supports("state.hibernate"))
            let rebootDetail = "The machine will stop and start again. Unsaved in-memory work may be lost."
            let reboot = MachineAction(machine: machine, title: "Reboot", verb: "reboot",
                                       confirmation: ("arrow.clockwise", rebootDetail))
            return [pause, hibernate, stop, reboot]
        case "standby", "hibernated":
            let wake = MachineAction(machine: machine, title: "Wake", verb: "wake-full", extra: ["--from", machine.powerState],
                                     enabled: machine.powerState == "hibernated" || machine.supports("lifecycle.standby_wake"),
                                     shortcut: "play.fill")
            return [wake, stop]
        case "stopped":
            return [MachineAction(machine: machine, title: "Start Machine", verb: "cold-start", shortcut: "play.fill")]
        default:
            return []
        }
    }

    private func open(_ url: URL, title: String) {
        if NSWorkspace.shared.open(url) { panel.dismiss() }
        else { showError(title, url.absoluteString) }
    }

    private func loadTemplates() {
        guard let origin = profile?.origin else { return }
        perform("Loading templates…", work: { cli in
            try cli.list(["templates", "list"], at: origin) as [Template]
        }, done: { result in
            switch result {
            case .success(let templates):
                guard case .machines = self.page, self.panel.isVisible else { return }
                self.show(.create(templates, origin))
            case .failure(let error): self.showError("Couldn’t Load Templates", error.localizedDescription)
            }
        })
    }

    private func renderCreate(_ templates: [Template], at origin: URL) {
        let header = backHeader("New machine", context: "in \(profile?.displayName ?? settings.profile)")
        let cancel = ActionButton("Cancel") { [weak self] _ in self?.show(.machines) }
        guard !templates.isEmpty else {
            dashboard.setPage(header: header, body: padded(label("Register a template to create a machine.", wrapping: true), y: 12),
                              footer: bar([filler(), cancel], height: 40))
            return
        }
        let name = NSTextField(string: "")
        name.bezelStyle = .roundedBezel
        name.placeholderString = "Optional: deepfork picks one"
        name.setAccessibilityLabel("Machine name")
        let choice = NSPopUpButton(frame: .zero, pullsDown: false)
        choice.setAccessibilityLabel("Template")
        choice.menu?.autoenablesItems = false
        for template in templates {
            choice.menu?.addItem(withTitle: template.title, action: nil, keyEquivalent: "")
        }
        choice.selectItem(at: 0)
        let size = SizePicker()
        let create = PrimaryButton("Create machine", plain: true) { [weak self] button in
            guard let self, self.busy == nil, templates.indices.contains(choice.indexOfSelectedItem),
                  self.profile?.origin == origin else { return }
            let entered = name.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
            let value = entered.isEmpty ? suggestedMachineName(excluding: Set(self.machines.map(\.name))) : entered
            let template = templates[choice.indexOfSelectedItem]
            let selection = size.selection
            button.isEnabled = false
            self.perform("Creating \(value)…", work: { cli in
                try cli.createMachine(named: value, template: template, size: selection, at: origin)
            }, done: { result in
                button.isEnabled = true
                switch result {
                case .success:
                    self.showFeedback("Created \(value).")
                    self.show(.machines)
                case .failure(let error): self.showError("Couldn’t Create \(value)", error.localizedDescription)
                }
                self.refresh()
            })
        }
        create.keyEquivalent = "\r"
        func section(_ title: String, _ view: NSView) -> NSView {
            column([label(title, size: 10.5, weight: .semibold, color: .secondaryLabelColor), view], spacing: 4)
        }
        let form = column([section("NAME", name), section("TEMPLATE", choice), section("SIZE", size)], spacing: 9)
        dashboard.setPage(header: header, body: padded(form, y: 10), footer: bar([filler(), cancel, create], height: 40))
        dashboard.view.window?.makeFirstResponder(name)
    }

    private func renderNameForm(header: NSView, fieldTitle: String, suggestion: String, note: String? = nil,
                                submitTitle: String, submit: @escaping (String) -> Void) {
        let name = NSTextField(string: suggestion)
        name.bezelStyle = .roundedBezel
        name.setAccessibilityLabel(fieldTitle)
        var fields: [NSView] = [label(fieldTitle.uppercased(), size: 10.5, weight: .semibold, color: .secondaryLabelColor), name]
        if let note { fields.append(label(note, size: 11.5, color: .secondaryLabelColor, wrapping: true)) }
        let cancel = ActionButton("Cancel") { [weak self] _ in self?.show(.machines) }
        let confirm = PrimaryButton(submitTitle, plain: true) { [weak self] _ in
            let value = name.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !value.isEmpty else {
                name.placeholderString = "Enter a name"
                self?.panel.makeFirstResponder(name)
                return
            }
            submit(value)
        }
        confirm.keyEquivalent = "\r"
        dashboard.setPage(header: header, body: padded(column(fields), y: 10), footer: bar([filler(), cancel, confirm], height: 40))
        dashboard.view.window?.makeFirstResponder(name)
    }

    private func confirm(_ confirmation: Confirmation) {
        pendingConfirmation = confirmation
        let cancel = ActionButton("Cancel") { [weak self] _ in self?.dismissInlineCard() }
        let accept = PrimaryButton(confirmation.buttonTitle, plain: true) { [weak self] _ in
            guard let self, let pending = self.pendingConfirmation else { return }
            self.dismissInlineCard()
            pending.perform()
        }
        accept.hasDestructiveAction = true
        dashboard.showCard(title: confirmation.title, message: confirmation.detail, symbol: confirmation.symbol,
                           buttons: [cancel, accept])
        updateChrome()
        presentPanel()
    }

    private func runMachineAction(_ action: MachineAction, at origin: URL, connectAfter: Bool = false) {
        let machine = action.machine
        mutate("\(action.title) \(machine.name)", at: origin) { cli in
            switch action.verb {
            case "delete": try cli.removeMachine(machine, at: origin)
            case "reboot": try cli.rebootMachine(machine, at: origin)
            default: try cli.changeMachine(machine, command: ["machines", action.verb] + action.extra, name: nil, at: origin)
            }
        } onSuccess: { [weak self] in
            if connectAfter { self?.openTerminal(machine.terminalArguments, at: origin, subject: machine.name) }
        }
    }

    private func mutate(_ title: String, at origin: URL, work: @escaping @Sendable (CLI) throws -> Void,
                        onSuccess: (@MainActor @Sendable () -> Void)? = nil) {
        guard busy == nil, profile?.origin == origin, inventoryProblem == nil else { return }
        show(.machines)
        perform("\(title)…", work: work, done: { result in
            switch result {
            case .success:
                self.showFeedback("Completed · \(title)")
                onSuccess?()
            case .failure(let error): self.showError(title, error.localizedDescription)
            }
            self.refresh()
        })
    }

    func openSettings() {
        panel.dismiss()
        activateApp()
        if preferences == nil {
            preferences = SettingsController(menu: self)
            preferences?.window?.center()
        }
        preferences?.update()
        if preferences?.window?.isMiniaturized == true { preferences?.window?.deminiaturize(nil) }
        preferences?.showWindow(nil)
        preferences?.window?.makeKeyAndOrderFront(nil)
        preferences?.window?.orderFrontRegardless()
        if Date().timeIntervalSince(lastRefresh) > 4 { refresh() }
    }

    func changeDaemon(_ command: [String], title: String) {
        perform("\(title)…", work: { cli in try cli.daemon(command) }, done: { result in
            switch result {
            case .success(let status):
                self.daemonStatus = status
                self.daemonProblem = nil
                if case .devices = self.page { self.renderPage() }
            case .failure(let error): self.showError(title, error.localizedDescription)
            }
        })
    }

    func loadDevices() {
        guard profile?.saved == true else { presentDevices(DeviceList(devices: nil, defaultDeviceId: nil)); return }
        perform("Loading devices…", work: { cli in try cli.read(["local", "devices"]) as DeviceList }, done: { result in
            switch result {
            case .success(let devices):
                if self.preferences?.window?.isVisible == true { self.presentDevices(devices) }
            case .failure(let error): self.showError("Couldn’t Load Devices", error.localizedDescription)
            }
        })
    }

    private func presentDevices(_ devices: DeviceList) {
        preferences?.window?.orderOut(nil)
        show(.devices(devices))
        presentPanel()
    }

    private func renderDevices(_ devices: DeviceList) {
        let back = iconButton("chevron.left", "Back to Settings") { [weak self] _ in
            self?.show(.machines)
            self?.openSettings()
        }
        var rows: [NSView] = []
        for device in devices.devices ?? [] {
            let state = !device.enabled ? "Disabled" : device.connected ? "Connected" : "Offline"
            let lastSeen = device.connected ? nil : device.lastSeenAt.map { "Seen \(displayTime($0))" }
            let detail = [state, device.platform, device.deviceId == profile?.deviceId ? "This Mac" : nil,
                          device.deviceId == devices.defaultDeviceId ? "Default" : nil, lastSeen]
                .compactMap { $0 }.joined(separator: " · ")
            let name = label(device.label.isEmpty ? device.deviceId : device.label, weight: .semibold)
            name.toolTip = device.deviceId
            rows += [name, label(detail, size: 11.5, color: .secondaryLabelColor), separator()]
        }
        if rows.isEmpty { rows.append(label("No devices are registered.", color: .secondaryLabelColor)) }
        let ssh = ActionButton("Synchronize SSH aliases") { [weak self] button in
            self?.changeDaemon(["settings", "--ssh-sync=\(button.state == .on)"], title: "Update SSH Sync")
        }
        ssh.setButtonType(.switch)
        ssh.state = daemonStatus?.sshSyncEnabled == true ? .on : .off
        let bridge = ActionButton("Enable local bridge") { [weak self] button in
            self?.changeDaemon(["settings", "--bridge=\(button.state == .on)"], title: "Update Local Bridge")
        }
        bridge.setButtonType(.switch)
        bridge.state = daemonStatus?.bridgeEnabled == true ? .on : .off
        ssh.isEnabled = daemonStatus != nil
        bridge.isEnabled = daemonStatus != nil
        let install = ActionButton("Install SSH Include") { [weak self] _ in self?.installSSHInclude() }
        install.isEnabled = profile?.saved == true
        let clipboard = ActionButton("Share Clipboard Image") { [weak self] _ in self?.shareClipboard() }
        clipboard.isEnabled = daemonStatus?.running == true && daemonStatus?.bridgeEnabled == true
        rows += [row([ssh, filler(), install]), row([bridge, filler(), clipboard])]
        if let status = daemonStatus, status.running && status.bridgeEnabled {
            let state = status.bridgeConnected ? "Local bridge connected" : "Local bridge waiting for connection"
            rows.append(label(state, size: 11.5, color: .secondaryLabelColor))
        }
        if let date = daemonStatus?.lastSshSyncAt {
            let aliases = daemonStatus?.sshAliasCount.map { " · \($0) aliases" } ?? ""
            rows.append(label("Last SSH sync \(displayTime(date))\(aliases)", size: 11.5, color: .secondaryLabelColor))
        }
        for problem in [daemonProblem, daemonStatus?.platformError, daemonStatus?.sshSyncError, daemonStatus?.bridgeError].compactMap({ $0 }) {
            rows.append(label(problem, size: 11.5, color: .systemRed, wrapping: true))
        }
        let scroll = ScrollColumn()
        let content = column([padded(column(rows), y: 12)])
        scroll.setRows(content)
        scroll.heightAnchor.constraint(equalToConstant: min(240, max(96, content.fittingSize.height))).isActive = true
        dashboard.setPage(header: bar([back, label("Devices", weight: .bold), filler()], height: 44), body: scroll, footer: nil)
    }

    private func installSSHInclude() {
        perform("Installing SSH Include…", work: { cli in
            try cli.run(["ssh-config", "sync", "--install"], at: nil)
        }, done: { result in
            switch result {
            case .success: self.showFeedback("Managed SSH Include installed.")
            case .failure(let error): self.showError("Couldn’t Install SSH Include", error.localizedDescription)
            }
        })
    }

    private func displayTime(_ value: String) -> String {
        let parser = ISO8601DateFormatter()
        parser.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = parser.date(from: value) { return date.formatted(date: .abbreviated, time: .shortened) }
        parser.formatOptions = [.withInternetDateTime]
        return parser.date(from: value)?.formatted(date: .abbreviated, time: .shortened) ?? value
    }

    private func shareClipboard() {
        guard busy == nil, daemonStatus?.running == true, daemonStatus?.bridgeEnabled == true else { return }
        let board = NSPasteboard.general
        let png = board.data(forType: .png) ?? board.data(forType: .tiff)
            .flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
        guard let png else {
            showError("No Clipboard Image", "Copy an image or take a screenshot to the clipboard.")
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
            case .success: self.showFeedback("Clipboard image shared with the local bridge.")
            case .failure(let error): self.showError("Couldn’t Share Clipboard Image", error.localizedDescription)
            }
        })
    }

    private func openTerminal(_ arguments: [String], at origin: URL? = nil, subject: String, in overrideChoice: TerminalChoice? = nil) {
        guard terminalProgress == nil else { return }
        dismissInlineCard()
        let choice = overrideChoice ?? terminalChoice
        terminalProgress = "Opening \(choice.title)…"
        updateChrome()
        let command = settings.cli.terminalCommand(arguments, at: origin)
        terminalLauncher.open(choice, custom: customTerminal, command: command) { [weak self] result in
            guard let self else { return }
            self.terminalProgress = nil
            self.updateChrome()
            switch result {
            case .success: self.panel.dismiss()
            case .failure(let error):
                let allowFallback = choice == .ghostty || (error as? TerminalError)?.offerTerminal == true
                let retry: (() -> Void)? = allowFallback ? { [weak self] in
                    self?.openTerminal(arguments, at: origin, subject: subject, in: .terminal)
                } : nil
                self.showError("Couldn’t Open \(choice.title) for \(subject)", error.localizedDescription, useTerminal: retry)
            }
        }
    }

    private func perform<Value: Sendable>(_ status: String, work: @escaping @Sendable (CLI) throws -> Value,
                                          done: @escaping @MainActor @Sendable (Result<Value, Error>) -> Void) {
        guard busy == nil else { return }
        dismissInlineCard()
        refreshID += 1
        isRefreshing = false
        feedback = nil
        busy = status
        updateChrome()
        let cli = settings.cli
        worker.async {
            let result = Result { try work(cli) }
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.busy = nil
                done(result)
                self.updateChrome()
            }
        }
    }

    private func showFeedback(_ message: String) {
        feedback = message
        feedbackTimer?.invalidate()
        let timer = Timer(timeInterval: 2, target: self, selector: #selector(clearFeedback(_:)), userInfo: nil, repeats: false)
        feedbackTimer = timer
        RunLoop.main.add(timer, forMode: .common)
    }

    @objc private func clearFeedback(_ timer: Timer) {
        feedbackTimer = nil
        feedback = nil
        updateChrome()
    }

    @discardableResult
    private func dismissInlineCard() -> Bool {
        guard dashboard.inlineCard != nil else { return false }
        pendingConfirmation = nil
        dashboard.setInlineCard(nil)
        updateChrome()
        return true
    }

    func showError(_ title: String, _ detail: String, useTerminal: (() -> Void)? = nil) {
        pendingConfirmation = nil
        var buttons = [ActionButton("Dismiss") { [weak self] _ in self?.dismissInlineCard() }]
        if let useTerminal {
            buttons.append(ActionButton("Open in Terminal") { _ in useTerminal() })
        }
        dashboard.showCard(title: title, message: detail, symbol: "exclamationmark.circle", buttons: buttons)
        updateChrome()
        presentPanel()
    }
}

@MainActor
private func activateApp() {
    if #available(macOS 14.0, *) { NSApp.activate() }
    else { NSApp.activate(ignoringOtherApps: true) }
}

MainActor.assumeIsolated {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    let delegate = SandboxMenu(settings: MenuSettings())
    app.delegate = delegate
    withExtendedLifetime(delegate) { app.run() }
}

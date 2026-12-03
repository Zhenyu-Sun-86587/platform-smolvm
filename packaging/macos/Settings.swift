import AppKit

@MainActor
final class SettingsController: NSWindowController {
    private unowned let appMenu: SandboxMenu
    private let terminal = NSPopUpButton(frame: .zero, pullsDown: false)
    private let executable = NSTextField(string: "")
    private let arguments = NSTextView()
    private let identity = label("", color: .secondaryLabelColor)
    private let server = label("", color: .secondaryLabelColor)
    private let pinned = tagView("Pinned")
    private let countSwitch = NSSwitch()
    private let loginSwitch = NSSwitch()
    private let daemon = label("", size: 11.5, color: .secondaryLabelColor)
    private let footnote = label("", size: 11.5, color: .secondaryLabelColor, wrapping: true)
    private lazy var customFields = makeCustomFields()
    private lazy var signIn = ActionButton("Sign In in Browser…") { [weak self] _ in self?.appMenu.signIn() }
    private lazy var signOut = ActionButton("Sign Out") { [weak self] _ in self?.appMenu.signOut() }
    private lazy var pair = ActionButton("Pair / Sign In…") { [weak self] _ in self?.appMenu.showPair() }
    private lazy var visibility = ActionButton("Hide from Menu Bar") { [weak self] _ in
        guard let self else { return }
        self.appMenu.setIconVisible(!self.appMenu.menuBarIconVisible)
    }
    private lazy var devices = ActionButton("Devices…") { [weak self] _ in self?.appMenu.loadDevices() }
    private lazy var daemonPower = ActionButton("Start") { [weak self] _ in
        guard let self else { return }
        let stop = self.appMenu.daemonStatus?.running == true
        self.appMenu.changeDaemon([stop ? "stop" : "start"], title: stop ? "Stop Daemon" : "Start Daemon")
    }
    private lazy var approval = ActionButton("Open Login Items & Extensions…", plain: true) { _ in
        LoginItem.openSystemSettings()
    }

    init(menu appMenu: SandboxMenu) {
        self.appMenu = appMenu
        let panel = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 440, height: 580),
                             styleMask: [.titled, .closable, .miniaturizable], backing: .buffered, defer: false)
        panel.title = "Sandbox Menu Settings"
        panel.isOpaque = true
        panel.backgroundColor = .windowBackgroundColor
        panel.isReleasedWhenClosed = false
        panel.collectionBehavior = [.moveToActiveSpace, .fullScreenAuxiliary]
        super.init(window: panel)

        terminal.controlSize = .small
        terminal.addItems(withTitles: TerminalChoice.allCases.map(\.title))
        terminal.target = self
        terminal.action = #selector(chooseTerminal)
        terminal.setAccessibilityLabel("Open shells in")
        let connect = section("Connect", rows: [setting("Open shells in", terminal), customFields])
        let account = section("Account", rows: [
            setting("Signed in as", identity), separator(), setting("Server", row([server, pinned], spacing: 4)), separator(),
            bar([signOut, signIn, pair, filler()], height: 34)
        ], notes: [note("Signing in or out here updates sandboxctl too.")])

        countSwitch.target = self
        countSwitch.action = #selector(changeCount)
        countSwitch.setAccessibilityLabel("Show how many machines are running")
        loginSwitch.target = self
        loginSwitch.action = #selector(changeLogin)
        loginSwitch.setAccessibilityLabel("Launch Sandbox Menu at login")
        for toggle in [countSwitch, loginSwitch] { toggle.controlSize = .small }
        approval.alignment = .left
        let quit = ActionButton("Quit Sandbox Menu") { _ in NSApp.terminate(nil) }
        let menubar = section("Menu bar", rows: [
            setting("Show how many machines are running", countSwitch), separator(),
            setting("Launch at login", loginSwitch), separator(),
            setting("Background sync", row([daemon, daemonPower, devices], spacing: 5)),
            separator(), bar([visibility, filler(), quit], height: 34)
        ], notes: [note("Run sandboxctl menubar show to bring the menu bar icon back. You can also reopen Sandbox Menu.app."),
                   footnote, approval])

        let path = label(appMenu.settings.cli.executable.path, color: .secondaryLabelColor)
        path.lineBreakMode = .byTruncatingMiddle
        path.toolTip = path.stringValue
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "Unknown"
        let about = section("About", rows: [setting("CLI", path), separator(),
                                           setting("Version", label(version, color: .secondaryLabelColor))])
        let scroll = ScrollColumn()
        scroll.drawsBackground = true
        scroll.backgroundColor = .windowBackgroundColor
        panel.contentView = scroll
        scroll.setRows(column([padded(column([connect, account, menubar, about], spacing: 14), x: 16, y: 14)]))
        update()
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    private func setting(_ title: String, _ control: NSView) -> NSView {
        let caption = label(title)
        caption.setContentCompressionResistancePriority(.required, for: .horizontal)
        return bar([caption, filler(), control], height: 32)
    }

    private func note(_ text: String) -> NSTextField {
        label(text, size: 11.5, color: .secondaryLabelColor, wrapping: true)
    }

    private func section(_ title: String, rows: [NSView], notes: [NSView] = []) -> NSView {
        let card = box(fill: NSColor.labelColor.withAlphaComponent(0.04), radius: 10)
        pin(column(rows, spacing: 0), in: card)
        let heading = padded(label(title, size: 13, weight: .bold), x: 8)
        var views = [heading, card as NSView]
        if !notes.isEmpty { views.append(padded(column(notes, spacing: 2), x: 8)) }
        return column(views)
    }

    private func makeCustomFields() -> NSView {
        let current = appMenu.customTerminal
        executable.stringValue = current.executable
        executable.placeholderString = "/absolute/path/to/terminal-launcher"
        executable.setAccessibilityLabel("Terminal launcher executable")
        arguments.isRichText = false
        arguments.isAutomaticQuoteSubstitutionEnabled = false
        arguments.isAutomaticDashSubstitutionEnabled = false
        arguments.string = current.arguments.joined(separator: "\n")
        arguments.setAccessibilityLabel("Terminal launcher arguments")
        let editor = NSScrollView()
        editor.documentView = arguments
        editor.hasVerticalScroller = true
        editor.heightAnchor.constraint(equalToConstant: 54).isActive = true
        arguments.autoresizingMask = [.width]
        let save = ActionButton("Save Terminal") { [weak self] _ in self?.saveTerminal() }
        let form = column([separator(), executable, note("One argument per line. Include {script} on its own line."),
                           editor, row([filler(), save])])
        return padded(form, x: 12, y: 8)
    }

    private func saveTerminal() {
        let value = CustomTerminal(executable: executable.stringValue.trimmingCharacters(in: .whitespacesAndNewlines),
                                   arguments: arguments.string.components(separatedBy: .newlines).filter { !$0.isEmpty })
        do {
            let path = try value.validatedURL().path
            appMenu.defaults.set(path, forKey: "customTerminalExecutable")
            appMenu.defaults.set(value.arguments, forKey: "customTerminalArguments")
            executable.stringValue = path
            window?.makeFirstResponder(nil)
        } catch { appMenu.showError("Couldn’t Save Terminal", error.localizedDescription) }
    }

    @objc private func chooseTerminal() {
        let index = terminal.indexOfSelectedItem
        guard TerminalChoice.allCases.indices.contains(index) else { return }
        appMenu.terminalChoice = TerminalChoice.allCases[index]
        update()
    }

    @objc private func changeCount() { appMenu.showsRunningCount = countSwitch.state == .on }

    @objc private func changeLogin() {
        do { try LoginItem.setEnabled(loginSwitch.state == .on) }
        catch { appMenu.showError("Couldn’t Change Launch at Login", error.localizedDescription) }
        update()
    }

    func update() {
        terminal.selectItem(withTitle: appMenu.terminalChoice.title)
        customFields.isHidden = appMenu.terminalChoice != .custom
        let signedIn = appMenu.profile?.saved == true
        identity.stringValue = signedIn ? (appMenu.profile?.accountName ?? appMenu.settings.profile) : "Not signed in"
        server.stringValue = appMenu.profile?.origin?.host ?? "—"
        pinned.isHidden = appMenu.profile?.certPinned != true
        server.toolTip = appMenu.profile?.origin?.absoluteString
        identity.toolTip = identity.stringValue
        signOut.isHidden = !signedIn
        signOut.isEnabled = appMenu.busy == nil
        signIn.isHidden = signedIn
        signIn.isEnabled = appMenu.busy == nil
        pair.isEnabled = appMenu.busy == nil
        visibility.title = appMenu.menuBarIconVisible ? "Hide from Menu Bar" : "Show in Menu Bar"
        countSwitch.state = appMenu.showsRunningCount ? .on : .off
        loginSwitch.state = LoginItem.isEnabled ? .on : .off
        loginSwitch.toolTip = LoginItem.statusDescription
        approval.isHidden = !LoginItem.requiresApproval
        let explanation = "Background sync can keep running after you quit Sandbox Menu."
        footnote.stringValue = LoginItem.requiresApproval
            ? "\(explanation) Approve Sandbox Menu in Login Items & Extensions." : explanation
        let running = appMenu.daemonStatus?.running == true
        daemon.stringValue = appMenu.daemonStatus == nil ? "Unknown" : running ? "On" : "Off"
        daemon.toolTip = appMenu.daemonStatus?.description ?? appMenu.daemonProblem
        daemonPower.title = running ? "Stop" : "Start"
        daemonPower.isEnabled = appMenu.busy == nil && appMenu.daemonStatus != nil && (running || signedIn)
        devices.isEnabled = appMenu.busy == nil
    }
}

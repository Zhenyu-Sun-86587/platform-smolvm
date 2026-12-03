import AppKit
import Combine

struct InlineError {
    let title: String
    let message: String
    var openInTerminal: (() -> Void)?
}

struct InlineConfirmation {
    let title: String
    let message: String
    let symbol: String
    let button: String
    let perform: () -> Void
}

@MainActor
final class MenuStore: ObservableObject {
    static let shared = MenuStore()
    let settings: MenuSettings
    let brandIcon: NSImage?
    private let launcher = TerminalLauncher()

    @Published private(set) var selectedProfile: String
    @Published private(set) var profiles: [String] = []
    @Published private(set) var profile: Profile?
    @Published private(set) var machines: [Machine] = []
    @Published private(set) var templates: [Template] = []
    @Published private(set) var devices = DeviceList(devices: [], defaultDeviceId: nil)
    @Published private(set) var daemonStatus: DaemonStatus?
    @Published private(set) var inventoryAvailable = false
    @Published private(set) var refreshing = false
    @Published private(set) var busy: String?
    @Published private(set) var feedback: String?
    @Published var inlineError: InlineError?
    @Published var confirmation: InlineConfirmation?
    @Published var page: MenuPage = .machines {
        didSet { confirmation = nil }
    }
    @Published var menuBarIconVisible: Bool {
        didSet { UserDefaults.standard.set(!menuBarIconVisible, forKey: "hideMenuBarIcon") }
    }
    @Published var showsRunningCount: Bool {
        didSet { UserDefaults.standard.set(showsRunningCount, forKey: "showRunningCount") }
    }
    @Published var terminalChoice: TerminalChoice {
        didSet { UserDefaults.standard.set(terminalChoice.rawValue, forKey: "terminalChoice") }
    }
    @Published private(set) var loginEnabled = LoginItem.isEnabled
    @Published private(set) var loginApproval = LoginItem.requiresApproval
    var panelOpen = false
    var settingsOpen = false

    private var refreshGeneration = 0
    private var lastRefreshProblem: String?
    private var feedbackTask: Task<Void, Never>?

    init(settings: MenuSettings = MenuSettings()) {
        self.settings = settings
        selectedProfile = settings.initialProfile
        let defaults = UserDefaults.standard
        defaults.register(defaults: ["showRunningCount": true])
        showsRunningCount = defaults.bool(forKey: "showRunningCount")
        menuBarIconVisible = !defaults.bool(forKey: "hideMenuBarIcon")
        terminalChoice = TerminalChoice(rawValue: defaults.string(forKey: "terminalChoice") ?? "") ?? .terminal
        brandIcon = NSImage(contentsOf: settings.menuIcon)
        brandIcon?.size = NSSize(width: 16, height: 16)
        brandIcon?.isTemplate = true
    }

    var signedIn: Bool { profile?.saved == true }
    var runningCount: Int { machines.filter { $0.powerState == "running" }.count }
    var customTerminal: CustomTerminal {
        let defaults = UserDefaults.standard
        return CustomTerminal(executable: defaults.string(forKey: "customTerminalExecutable") ?? "",
                              arguments: defaults.stringArray(forKey: "customTerminalArguments") ?? [CustomTerminal.scriptArgument])
    }

    func selectProfile(_ name: String) {
        guard name != selectedProfile, profiles.contains(name), busy == nil else { return }
        invalidateRefresh()
        selectedProfile = name
        profile = nil
        resetAccount()
        refresh()
    }

    private func resetAccount() {
        machines = []
        templates = []
        devices = DeviceList(devices: [], defaultDeviceId: nil)
        daemonStatus = nil
        inventoryAvailable = false
        inlineError = nil
        lastRefreshProblem = nil
        feedback = nil
        page = .machines
    }

    private func invalidateRefresh() {
        refreshGeneration += 1
        refreshing = false
    }

    func retryRefresh() {
        lastRefreshProblem = nil
        refresh()
    }

    func refresh() {
        loginEnabled = LoginItem.isEnabled
        loginApproval = LoginItem.requiresApproval
        guard !refreshing, busy == nil else { return }
        refreshing = true
        let generation = refreshGeneration
        let settings = self.settings
        let name = selectedProfile
        let cli = settings.cli(for: name)
        Task {
            let (names, account, inventory, daemon) = await Task.detached(priority: .utility) {
                let names = settings.profileNames(including: name)
                let account = Result { try cli.read(["profile", "status"]) as Profile }
                let inventory = Result {
                    let profile = try account.get()
                    guard profile.saved, let origin = profile.origin else { return [Machine]() }
                    let machines: [Machine] = try cli.list(["machines", "list"], at: origin)
                    return machines.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
                }
                return (names, account, inventory, Result { try cli.daemon(["status"]) })
            }.value
            guard generation == refreshGeneration else { return }
            refreshing = false
            profiles = names
            let next = try? account.get()
            if profile != next, profile != nil { resetAccount() }
            profile = next
            daemonStatus = try? daemon.get()
            var problems: [String] = []
            switch inventory {
            case .success(let values):
                inventoryAvailable = true
                machines = values
            case .failure(let error):
                inventoryAvailable = false
                problems.append(error.localizedDescription)
            }
            if case .failure(let error) = daemon, !problems.contains(error.localizedDescription) {
                problems.append(error.localizedDescription)
            }
            let problem = problems.joined(separator: "\n")
            if !problem.isEmpty, lastRefreshProblem != problem, inlineError == nil {
                inlineError = InlineError(title: "Couldn’t refresh Sandbox Menu", message: problem)
                lastRefreshProblem = problem
            } else if problem.isEmpty {
                if inlineError?.title == "Couldn’t refresh Sandbox Menu" { inlineError = nil }
                lastRefreshProblem = nil
            }
        }
    }

    private func announce(_ message: String) {
        feedbackTask?.cancel()
        feedback = message
        feedbackTask = Task {
            do { try await Task.sleep(nanoseconds: 2_000_000_000) } catch { return }
            feedback = nil
        }
    }

    private func perform<Value: Sendable>(_ status: String, errorTitle: String,
                                          work: @escaping @Sendable (CLI) throws -> Value,
                                          onError: ((Error) -> Void)? = nil,
                                          success: @escaping (Value) -> Void) {
        guard busy == nil else { return }
        invalidateRefresh()
        busy = status
        feedback = nil
        inlineError = nil
        confirmation = nil
        let cli = settings.cli(for: selectedProfile)
        Task {
            let result = await Task.detached(priority: .userInitiated) { Result { try work(cli) } }.value
            busy = nil
            switch result {
            case .success(let value): success(value)
            case .failure(let error):
                if let onError { onError(error) }
                else { inlineError = InlineError(title: errorTitle, message: error.localizedDescription) }
            }
            refresh()
        }
    }

    func report(_ title: String, _ error: Error) {
        inlineError = InlineError(title: title, message: error.localizedDescription)
    }

    func loadTemplates() {
        guard inventoryAvailable, let origin = profile?.origin else { return }
        templates = []
        page = .create
        perform("Loading templates…", errorTitle: "Couldn’t load templates") { cli in
            try cli.list(["templates", "list"], at: origin) as [Template]
        } success: { self.templates = $0 }
    }

    func create(name: String, template: Template, size: MachineSize) {
        guard inventoryAvailable, let origin = profile?.origin else { return }
        let entry = name.trimmingCharacters(in: .whitespacesAndNewlines)
        let name = entry.isEmpty ? suggestedMachineName(excluding: Set(machines.map(\.name))) : entry
        perform("Creating \(name)…", errorTitle: "Couldn’t create \(name)") { cli in
            try cli.createMachine(named: name, template: template, size: size, at: origin)
        } success: {
            self.page = .machines
            self.announce("Created \(name).")
        }
    }

    private func currentOrigin(for machine: Machine) -> URL? {
        guard inventoryAvailable, machines.contains(machine), !machine.operationInProgress else {
            inlineError = InlineError(title: "Machine changed", message: "Refresh and choose the action again.")
            return nil
        }
        return profile?.origin
    }

    func save(_ form: MenuPage, name: String) {
        let machine: Machine
        let command: [String]
        let status: String
        switch form {
        case .fork(let source):
            machine = source
            command = ["fork"]
            status = "Forking \(source.name)"
        case .snapshot(let source):
            machine = source
            command = ["snapshots", "save"]
            status = "Saving snapshot"
        default: return
        }
        let value = name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !value.isEmpty, let origin = currentOrigin(for: machine) else { return }
        perform("\(status)…", errorTitle: status) { cli in
            try cli.changeMachine(machine, command: command, name: value, at: origin)
        } success: {
            self.page = .machines
            self.announce("Saved \(value).")
        }
    }

    func power(_ action: PowerAction, machine: Machine, connectAfter: Bool = false) {
        guard busy == nil, action.enabled(for: machine), let origin = currentOrigin(for: machine) else { return }
        let title = "\(action.rawValue) \(machine.name)"
        let run = {
            guard self.currentOrigin(for: machine) == origin else { return }
            self.perform("\(title)…", errorTitle: title) { cli in
                try action.run(cli, machine: machine, at: origin)
            } success: {
                self.announce("Completed · \(title)")
                if connectAfter { self.openTerminal(machine.terminalArguments, at: origin) }
            }
        }
        if let prompt = action.prompt(for: machine) {
            confirmation = InlineConfirmation(title: "\(title)?", message: prompt.message,
                                              symbol: prompt.symbol, button: action.rawValue, perform: run)
        } else { run() }
    }

    func connect(_ machine: Machine) {
        guard machine.canConnect, let origin = currentOrigin(for: machine) else { return }
        if machine.powerState == "running" { openTerminal(machine.terminalArguments, at: origin) }
        else { power(.wake, machine: machine, connectAfter: true) }
    }

    func pair(_ entry: String, success: @escaping () -> Void) {
        do { connect(using: try ConnectionInput(entry), success: success) }
        catch { report("Couldn’t pair server", error) }
    }

    private func connect(using input: ConnectionInput, success: @escaping () -> Void) {
        switch input {
        case .server(let url):
            if signedIn, let current = profile?.origin, !Self.sameOrigin(url, current) {
                confirmSwitch(input, success: success)
            } else {
                openTerminal(["login", url.absoluteString, "--browser", "--no-ssh-config"], onSuccess: success)
            }
        case .code(let code):
            perform("Pairing server…", errorTitle: "Couldn’t pair server", work: { try $0.pair(code) }, onError: { error in
                let message = error.localizedDescription.replacingOccurrences(of: code, with: "[Pair Code]")
                if self.signedIn, message.contains("profile is bound to a different origin") {
                    self.confirmSwitch(input, success: success)
                } else { self.inlineError = InlineError(title: "Couldn’t pair server", message: message) }
            }) {
                self.profile = nil
                self.resetAccount()
                success()
                self.announce("Server paired.")
            }
        }
    }

    private static func sameOrigin(_ lhs: URL, _ rhs: URL) -> Bool {
        func port(_ url: URL) -> Int { url.port ?? (url.scheme?.lowercased() == "https" ? 443 : 80) }
        return lhs.scheme?.lowercased() == rhs.scheme?.lowercased()
            && lhs.host?.lowercased() == rhs.host?.lowercased() && port(lhs) == port(rhs)
    }

    private func confirmSwitch(_ input: ConnectionInput, success: @escaping () -> Void) {
        confirmation = InlineConfirmation(title: "Switch servers?",
            message: "Sign out of \(profile?.displayName ?? selectedProfile) and connect this profile to the new server.",
            symbol: "arrow.triangle.2.circlepath", button: "Sign Out & Connect") {
                self.signOut { self.connect(using: input, success: success) }
            }
    }

    func signOut(then next: (() -> Void)? = nil) {
        perform("Signing out…", errorTitle: "Couldn’t sign out", work: { try $0.run(["logout"], at: nil) }) { _ in
            self.profile = nil
            self.resetAccount()
            next?()
        }
    }

    func openTerminal(_ arguments: [String], at origin: URL? = nil, using choice: TerminalChoice? = nil,
                      onSuccess: (() -> Void)? = nil) {
        guard busy == nil else { return }
        let terminal = choice ?? terminalChoice
        let command = settings.cli(for: selectedProfile).terminalCommand(arguments, at: origin)
        busy = "Opening \(terminal.title)…"
        inlineError = nil
        launcher.open(terminal, custom: customTerminal, command: command) { result in
            self.busy = nil
            switch result {
            case .success:
                onSuccess?()
                self.refresh()
            case .failure(let error):
                let retry = terminal == .ghostty || (error as? TerminalError)?.offerTerminal == true
                self.inlineError = InlineError(title: "Couldn’t open \(terminal.title)", message: error.localizedDescription,
                    openInTerminal: retry ? { self.openTerminal(arguments, at: origin, using: .terminal, onSuccess: onSuccess) } : nil)
            }
        }
    }

    func open(_ url: URL?) {
        guard let url else { return }
        if !NSWorkspace.shared.open(url) { inlineError = InlineError(title: "Couldn’t open URL", message: url.absoluteString) }
    }

    func copy(_ text: String) {
        NSPasteboard.general.clearContents()
        if NSPasteboard.general.setString(text, forType: .string) { announce("Copied.") }
        else { inlineError = InlineError(title: "Couldn’t copy", message: "The clipboard is unavailable.") }
    }

    func saveCustomTerminal(_ executable: String, arguments: String) {
        let custom = CustomTerminal(executable: executable.trimmingCharacters(in: .whitespacesAndNewlines),
                                    arguments: arguments.components(separatedBy: .newlines).filter { !$0.isEmpty })
        do {
            let path = try custom.validatedURL().path
            UserDefaults.standard.set(path, forKey: "customTerminalExecutable")
            UserDefaults.standard.set(custom.arguments, forKey: "customTerminalArguments")
            announce("Terminal saved.")
        } catch { report("Couldn’t save terminal", error) }
    }

    func setLoginEnabled(_ enabled: Bool) {
        do { try LoginItem.setEnabled(enabled) } catch { report("Couldn’t change launch at login", error) }
        loginEnabled = LoginItem.isEnabled
        loginApproval = LoginItem.requiresApproval
    }

    func changeDaemon(_ command: [String]) {
        perform("Updating background sync…", errorTitle: "Couldn’t update background sync",
                work: { try $0.daemon(command) }) { self.daemonStatus = $0 }
    }

    func loadDevices() {
        devices = DeviceList(devices: [], defaultDeviceId: nil)
        guard signedIn else { return }
        perform("Loading devices…", errorTitle: "Couldn’t load devices",
                work: { try $0.read(["local", "devices"]) as DeviceList }) { self.devices = $0 }
    }

    func revoke(_ device: DeviceList.Device) {
        let label = device.label.isEmpty ? device.deviceId : device.label
        confirmation = InlineConfirmation(title: "Revoke \(label)?", message: "This device will need to pair again.",
                                          symbol: "minus.circle", button: "Revoke") {
            if device.deviceId == self.profile?.deviceId { self.signOut(); return }
            self.perform("Revoking \(label)…", errorTitle: "Couldn’t revoke device", work: {
                try $0.run(["local", "device", "revoke", "--", device.deviceId], at: nil)
            }) { _ in self.loadDevices() }
        }
    }

    func installSSHInclude() {
        perform("Installing SSH Include…", errorTitle: "Couldn’t install SSH Include",
                work: { try $0.run(["ssh-config", "sync", "--install"], at: nil) }) { _ in
            self.announce("Managed SSH Include installed.")
        }
    }

    func shareClipboard() {
        let board = NSPasteboard.general
        let png = board.data(forType: .png) ?? board.data(forType: .tiff)
            .flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
        guard let png else {
            inlineError = InlineError(title: "No clipboard image", message: "Copy an image or take a screenshot to the clipboard.")
            return
        }
        perform("Sharing clipboard image…", errorTitle: "Couldn’t share clipboard image") { cli in
            let manager = FileManager.default
            let folder = manager.temporaryDirectory.appendingPathComponent("sandbox-clipboard-" + UUID().uuidString)
            try manager.createDirectory(at: folder, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
            defer { try? manager.removeItem(at: folder) }
            let file = folder.appendingPathComponent("clipboard.png")
            try png.write(to: file)
            try cli.run(["local", "clipboard", "publish", "--", file.path], at: nil)
        } success: { self.announce("Clipboard image shared with the local bridge.") }
    }
}

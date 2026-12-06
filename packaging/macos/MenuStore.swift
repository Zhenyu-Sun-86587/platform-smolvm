import AppKit
import Observation

struct InlineError {
    let title: String
    let message: String
    var openInTerminal: (@MainActor () -> Void)?
}

struct InlineConfirmation {
    let title: String
    let message: String
    let symbol: String
    let button: String
    let perform: @MainActor () -> Void
}

@Observable @MainActor
final class MenuStore {
    let settings: MenuSettings

    private(set) var selectedProfile: String
    private(set) var profiles: [String] = []
    private(set) var organizations: [MenuOrganization] = []
    private(set) var activeOrganization: String?
    private(set) var profile: Profile?
    private(set) var machines: [Machine] = []
    private(set) var templates: [Template] = []
    private(set) var snapshots: [MachineSnapshot] = []
    private(set) var devices = DeviceList(devices: [], defaultDeviceId: nil)
    private(set) var daemonStatus: DaemonStatus?
    private(set) var inventoryAvailable = false
    private(set) var refreshing = false
    private(set) var busy: String?
    private(set) var activeMachineID: String?
    private(set) var feedback: String?
    var inlineError: InlineError?
    var confirmation: InlineConfirmation?
    var expandedMachineActionsID: String?
    var page: MenuPage = .machines {
        didSet {
            confirmation = nil
            expandedMachineActionsID = nil
        }
    }
    var menuBarIconVisible: Bool {
        didSet { UserDefaults.standard.set(!menuBarIconVisible, forKey: "hideMenuBarIcon") }
    }
    var showsRunningCount: Bool {
        didSet { UserDefaults.standard.set(showsRunningCount, forKey: "showRunningCount") }
    }
    var terminalChoice: TerminalChoice {
        didSet { UserDefaults.standard.set(terminalChoice.rawValue, forKey: "terminalChoice") }
    }
    private(set) var loginEnabled = LoginItem.isEnabled
    private(set) var loginApproval = LoginItem.requiresApproval

    @ObservationIgnored private var refreshGeneration = 0
    @ObservationIgnored private var lastRefreshProblem: String?
    @ObservationIgnored private var feedbackTask: Task<Void, Never>?

    init(settings: MenuSettings = MenuSettings()) {
        self.settings = settings
        selectedProfile = settings.initialProfile
        let defaults = UserDefaults.standard
        defaults.register(defaults: ["showRunningCount": true])
        showsRunningCount = defaults.bool(forKey: "showRunningCount")
        menuBarIconVisible = !defaults.bool(forKey: "hideMenuBarIcon")
        terminalChoice = TerminalChoice(rawValue: defaults.string(forKey: "terminalChoice") ?? "") ?? .terminal
    }

    func status(of machine: Machine) -> String {
        activeMachineID == machine.machineId ? "Working…" : machine.status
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

    private var organizationPreference: String {
        "organization:" + settings.config.path + ":" + selectedProfile
    }

    func selectOrganization(_ id: String) {
        guard activeOrganization != id, organizations.contains(where: { $0.organizationId == id }), busy == nil else { return }
        UserDefaults.standard.set(id, forKey: organizationPreference)
        invalidateRefresh()
        machines = []
        expandedMachineActionsID = nil
        templates = []
        snapshots = []
        inventoryAvailable = false
        refresh()
    }

    private func resetAccount() {
        organizations = []
        activeOrganization = nil
        machines = []
        templates = []
        snapshots = []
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
        let selected = UserDefaults.standard.string(forKey: organizationPreference)
            ?? activeOrganization
        Task {
            let snapshot = await Task.detached(priority: .utility) {
                MenuRefresh(settings: settings, name: name, selected: selected)
            }.value
            guard generation == refreshGeneration else { return }
            profiles = snapshot.profileNames
            if profile != snapshot.profile, profile != nil { resetAccount() }
            profile = snapshot.profile
            organizations = snapshot.organizations
            activeOrganization = snapshot.activeOrganization
            daemonStatus = try? snapshot.daemon.get()
            var problems: [String] = []
            switch snapshot.inventory {
            case .success(let values):
                inventoryAvailable = true
                if machines != values { machines = values }
                if let id = expandedMachineActionsID, !values.contains(where: { $0.machineId == id }) {
                    expandedMachineActionsID = nil
                }
            case .failure(let error):
                inventoryAvailable = false
                problems.append(error.localizedDescription)
            }
            if case .failure(let error) = snapshot.daemon, !problems.contains(error.localizedDescription) {
                problems.append(error.localizedDescription)
            }
            let problem = problems.joined(separator: "\n")
            if !problem.isEmpty, lastRefreshProblem != problem, inlineError == nil {
                inlineError = InlineError(title: "Couldn’t refresh Pocket Menu", message: problem)
                lastRefreshProblem = problem
            } else if problem.isEmpty {
                if inlineError?.title == "Couldn’t refresh Pocket Menu" { inlineError = nil }
                lastRefreshProblem = nil
            }
            refreshing = false
        }
    }

    private func announce(_ message: String) {
        feedbackTask?.cancel()
        feedback = message
        feedbackTask = Task {
            do { try await Task.sleep(for: .seconds(2)) } catch { return }
            feedback = nil
        }
    }

    private func perform<Value: Sendable>(_ status: String, errorTitle: String, machineID: String? = nil,
                                          work: @escaping @Sendable (CLI) throws -> Value,
                                          onError: (@MainActor (Error) -> Void)? = nil,
                                          success: @escaping @MainActor (Value) -> Void) {
        guard busy == nil else { return }
        invalidateRefresh()
        activeMachineID = machineID
        busy = status
        feedback = nil
        inlineError = nil
        confirmation = nil
        let cli = settings.cli(for: selectedProfile, organization: activeOrganization)
        Task {
            let result = await Task.detached(priority: .userInitiated) { Result { try work(cli) } }.value
            activeMachineID = nil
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

    private func report(_ title: String, _ error: Error) {
        inlineError = InlineError(title: title, message: error.localizedDescription)
    }

    func loadTemplates() {
        guard inventoryAvailable, let origin = profile?.origin else { return }
        templates = []
        page = .create
        perform("Loading templates…", errorTitle: "Couldn’t load templates") { cli in
            try cli.templates(at: origin)
        } success: { self.templates = $0 }
    }

    func loadSnapshots() {
        guard inventoryAvailable, let origin = profile?.origin else { return }
        snapshots = []
        perform("Loading snapshots…", errorTitle: "Couldn’t load snapshots") { cli in
            try cli.snapshots(at: origin)
        } success: { self.snapshots = $0 }
    }

    func create(name: String, source: MachineCreateSource, connectAfter: Bool) {
        guard inventoryAvailable, let origin = profile?.origin else { return }
        perform("Creating \(name)…", errorTitle: "Couldn’t create \(name)") { cli in
            try cli.createMachine(named: name, source: source, at: origin)
        } success: { id in
            self.page = .machines
            self.announce("Created \(name).")
            if connectAfter {
                guard let id, !id.isEmpty else {
                    self.inlineError = InlineError(title: "Created \(name)", message: "The server omitted the machine ID. Connect from the machine list.")
                    return
                }
                self.openMachineTerminal(id, at: origin)
            }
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
        perform("\(status)…", errorTitle: status, machineID: machine.machineId) { cli in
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
            self.perform("\(title)…", errorTitle: title, machineID: machine.machineId) { cli in
                try action.run(cli, machine: machine, at: origin)
            } success: {
                self.announce("Completed · \(title)")
                if connectAfter { self.openMachineTerminal(machine.machineId, at: origin) }
            }
        }
        if let prompt = action.prompt(for: machine) {
            confirmation = InlineConfirmation(title: "\(title)?", message: prompt.message,
                                              symbol: prompt.symbol, button: action.rawValue, perform: run)
        } else { run() }
    }

    func connect(_ machine: Machine) {
        guard machine.canConnect, let origin = currentOrigin(for: machine) else { return }
        if machine.powerState == "running" { openMachineTerminal(machine.machineId, at: origin) }
        else { power(.wake, machine: machine, connectAfter: true) }
    }

    private func openMachineTerminal(_ id: String, at origin: URL) {
        openTerminal(["connect", "--", id], at: origin)
    }

    func browserLogin(onSuccess: (@MainActor () -> Void)? = nil) {
        openTerminal(["login", "--browser", "--no-ssh-config"], onSuccess: onSuccess)
    }

    func pair(_ entry: String, success: @escaping @MainActor () -> Void) {
        do { connect(using: try ConnectionInput(entry), success: success) }
        catch { report("Couldn’t pair server", error) }
    }

    private func connect(using input: ConnectionInput, success: @escaping @MainActor () -> Void) {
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

    private func confirmSwitch(_ input: ConnectionInput, success: @escaping @MainActor () -> Void) {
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
                      onSuccess: (@MainActor () -> Void)? = nil) {
        guard busy == nil else { return }
        let terminal = choice ?? terminalChoice
        let command = settings.cli(for: selectedProfile, organization: activeOrganization).terminalCommand(arguments, at: origin)
        invalidateRefresh()
        busy = "Opening \(terminal.title)…"
        inlineError = nil
        Task {
            do {
                try await TerminalLauncher.open(terminal, custom: customTerminal, command: command)
                busy = nil
                onSuccess?()
                refresh()
            } catch {
                busy = nil
                var banner = InlineError(title: "Couldn’t open \(terminal.title)", message: error.localizedDescription)
                if terminal == .ghostty || (error as? TerminalError)?.offerTerminal == true {
                    banner.openInTerminal = { [weak self] in
                        self?.openTerminal(arguments, at: origin, using: .terminal, onSuccess: onSuccess)
                    }
                }
                inlineError = banner
                refresh()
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

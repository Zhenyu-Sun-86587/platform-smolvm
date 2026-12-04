import Foundation

struct MenuSettings: Sendable {
    let executable: URL
    let config: URL
    let initialProfile: String
    let menuIcon: URL

    init(arguments: [String] = Array(CommandLine.arguments.dropFirst()),
         environment: [String: String] = ProcessInfo.processInfo.environment) {
        var options: [String: String] = [:]
        var args = arguments.makeIterator()
        while let key = args.next() {
            if ["--profile", "--config-dir", "--brand-dir"].contains(key) { options[key] = args.next() }
        }
        executable = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/sandboxctl")
        config = (options["--config-dir"] ?? environment["SANDBOXCTL_CONFIG_DIR"]).map { URL(fileURLWithPath: $0) }
            ?? FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
                .appendingPathComponent("sandboxctl")
        initialProfile = options["--profile"] ?? environment["SANDBOX_PROFILE"] ?? "default"
        let brand = (options["--brand-dir"] ?? environment["SANDBOXCTL_BRAND_DIR"]).map { URL(fileURLWithPath: $0) }
            ?? config.appendingPathComponent("brand")
        menuIcon = brand.appendingPathComponent("menu-icon.png")
    }

    func cli(for profile: String, organization: String? = nil) -> CLI {
        let scope = organization.map { ["--organization", $0] } ?? []
        return CLI(executable: executable, options: ["--profile", profile, "--config-dir", config.path] + scope)
    }

    // Match sandboxctl's profile completion. Only sandboxctl reads the credentials.
    func profileNames(including current: String) -> [String] {
        let directory = config.appendingPathComponent("profiles")
        let entries = (try? FileManager.default.contentsOfDirectory(at: directory,
            includingPropertiesForKeys: [.isDirectoryKey, .isSymbolicLinkKey], options: [.skipsHiddenFiles])) ?? []
        var names: Set<String> = [current]
        for entry in entries {
            let name = entry.lastPathComponent
            guard name.range(of: #"^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$"#, options: .regularExpression) != nil,
                  let info = try? entry.resourceValues(forKeys: [.isDirectoryKey, .isSymbolicLinkKey]),
                  info.isDirectory == true, info.isSymbolicLink != true,
                  (try? entry.appendingPathComponent("profile.json").resourceValues(forKeys: [.isRegularFileKey]))?.isRegularFile == true
            else { continue }
            names.insert(name)
        }
        return names.sorted()
    }
}

struct MenuOrganization: Decodable, Sendable {
    let organizationId: String
    let name: String
}

private struct ActiveMenuOrganization: Decodable {
    let organizationId: String?
}

// Blocking CLI reads for one profile, collected off the main actor.
struct MenuRefresh: Sendable {
    let profileNames: [String]
    let profile: Profile?
    let inventory: Result<[Machine], Error>
    let organizations: [MenuOrganization]
    let activeOrganization: String?
    let daemon: Result<DaemonStatus, Error>

    init(settings: MenuSettings, name: String, selected: String?) {
        let unscoped = settings.cli(for: name)
        profileNames = settings.profileNames(including: name)
        let account = Result { try unscoped.read(["profile", "status"]) as Profile }
        profile = try? account.get()
        let available: [MenuOrganization]
        if let profile, profile.saved, let origin = profile.origin {
            available = (try? unscoped.list(["organization", "list"], at: origin)) ?? []
            let current = try? unscoped.read(["organization", "current"], at: origin) as ActiveMenuOrganization
            activeOrganization = available.contains(where: { $0.organizationId == selected }) ? selected : current?.organizationId
        } else {
            available = []
            activeOrganization = nil
        }
        organizations = available
        let cli = settings.cli(for: name, organization: activeOrganization)
        inventory = Result {
            let account = try account.get()
            guard account.saved, let origin = account.origin else { return [] }
            let machines: [Machine] = try cli.list(["machines", "list"], at: origin)
            return machines.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
        }
        daemon = Result { try cli.daemon(["status"]) }
    }
}

enum MenuPage: Equatable {
    case machines, create, fork(Machine), snapshot(Machine), pair, devices

    var title: String {
        switch self {
        case .machines: return "Machines"
        case .create: return "New machine"
        case .fork(let machine): return "Fork \(machine.name)"
        case .snapshot(let machine): return "Save snapshot of \(machine.name)"
        case .pair: return "Pair / Sign In"
        case .devices: return "Devices"
        }
    }
}

enum PowerAction: String, Sendable {
    case pause = "Pause", hibernate = "Hibernate", stop = "Stop", reboot = "Reboot"
    case wake = "Wake", start = "Start", remove = "Remove"

    static func available(for machine: Machine) -> [Self] {
        switch machine.powerState {
        case "running": return [.pause, .hibernate, .stop, .reboot, .remove]
        case "standby", "hibernated": return [.wake, .stop, .remove]
        case "stopped": return [.start, .remove]
        default: return [.remove]
        }
    }

    func enabled(for machine: Machine) -> Bool {
        guard !machine.operationInProgress, Self.available(for: machine).contains(self) else { return false }
        switch self {
        case .pause: return machine.supports("lifecycle.standby")
        case .hibernate: return machine.supports("state.hibernate")
        case .wake: return machine.powerState == "hibernated" || machine.supports("lifecycle.standby_wake")
        case .remove, .reboot: return machine.revision > 0
        default: return true
        }
    }

    func prompt(for machine: Machine) -> (symbol: String, message: String)? {
        switch self {
        case .stop: return ("power", "The workspace will shut down and in-memory work may be lost.")
        case .reboot: return ("arrow.clockwise", "The machine will stop and start again. Unsaved in-memory work may be lost.")
        case .remove: return ("trash", "Permanently deletes \(machine.name) and its disk. This cannot be undone. Any snapshots you captured from it are kept.")
        default: return nil
        }
    }

    func run(_ cli: CLI, machine: Machine, at origin: URL) throws {
        let command: [String]
        switch self {
        case .pause: command = ["standby"]
        case .hibernate: command = ["hibernate"]
        case .stop: command = ["stop"]
        case .wake: command = ["wake-full", "--from", machine.powerState]
        case .start: command = ["cold-start"]
        case .remove: return try cli.removeMachine(machine, at: origin)
        case .reboot: return try cli.rebootMachine(machine, at: origin)
        }
        try cli.changeMachine(machine, command: ["machines"] + command, name: nil, at: origin)
    }
}

import Foundation

struct CLIError: LocalizedError {
    let message: String
    var errorDescription: String? { message }

    static func commandFailed(stderr: Data, stdout: Data, status: Int32) -> CLIError {
        struct Envelope: Decodable {
            struct Detail: Decodable { let message: String }
            let error: Detail
        }
        func message(in data: Data) -> String? {
            let envelope = try? JSONDecoder().decode(Envelope.self, from: data)
            return envelope?.error.message.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        for stream in [stderr, stdout] {
            if let detail = message(in: stream), !detail.isEmpty { return CLIError(message: detail) }
            // The CLI can also write progress before its final compact error envelope.
            for line in stream.split(separator: 0x0a).reversed() where line.first == 0x7b {
                if let detail = message(in: Data(line)), !detail.isEmpty { return CLIError(message: detail) }
            }
        }
        let diagnostic = String(decoding: stderr, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        if let line = diagnostic.split(whereSeparator: \.isNewline).first,
           !line.hasPrefix("{"), !line.hasPrefix("[") {
            return CLIError(message: String(line.prefix(1024)).trimmingCharacters(in: .whitespaces))
        }
        return CLIError(message: "sandboxctl exited with status \(status).")
    }
}

struct Profile: Decodable, Equatable {
    let profile: String
    let saved: Bool
    let origin: URL?
    let deviceId: String?
    let username: String?
    let certPinned: Bool?

    var accountName: String {
        if let username, !username.isEmpty { return username }
        if let host = origin?.host, !host.isEmpty { return host }
        return profile
    }

    var displayName: String {
        guard saved else { return "Not signed in" }
        guard let host = origin?.host, !host.isEmpty else { return accountName }
        if let username, !username.isEmpty {
            return "\(username) · \(host)"
        }
        return host
    }
}

struct DaemonStatus: Decodable {
    let ipcVersion: Int
    let profile: String
    let saved: Bool
    let origin: URL?
    let deviceId: String?
    let running: Bool
    let sshSyncEnabled: Bool
    let bridgeEnabled: Bool
    let platformConnected: Bool
    let bridgeConnected: Bool
    let lastSshSyncAt: String?
    let sshAliasCount: Int?
    let sshSyncError: String?
    let platformError: String?
    let bridgeError: String?

    var description: String {
        guard running else { return "Daemon stopped" }
        return platformConnected ? "Daemon connected" : "Daemon running · platform offline"
    }
}

struct DeviceList: Decodable {
    struct Device: Decodable {
        let deviceId: String
        let label: String
        let connected: Bool
        let enabled: Bool
        let platform: String?
        let lastSeenAt: String?
    }

    let devices: [Device]?
    let defaultDeviceId: String?
}

struct Page<Item: Decodable>: Decodable {
    let items: [Item]
    let nextCursor: String?
}

struct Machine: Decodable, Equatable {
    struct Capability: Decodable, Equatable {
        let supported: Bool
        let status: String?
    }

    struct Resources: Decodable, Equatable {
        let cpuCount: Int?
        let memoryMib: Int?
        let storageGib: Int?

        var description: String {
            var fields: [String] = []
            if let cpuCount, cpuCount > 0 { fields.append("\(cpuCount) vCPU") }
            if let memoryMib, memoryMib > 0 {
                if memoryMib == 512 { fields.append("0.5 GiB") }
                else if memoryMib.isMultiple(of: 1024) { fields.append("\(memoryMib / 1024) GiB") }
                else { fields.append("\(memoryMib) MiB") }
            }
            return fields.joined(separator: " · ")
        }
    }

    let machineId: String
    let name: String
    let powerState: String
    let revision: Int64
    let bindingGeneration: Int64
    let webUrl: URL?
    let desktopProfile: String?
    let resources: Resources?
    let memoryForkProfile: String?
    let capabilities: [String: Capability]?
    let blockedReasons: [String]?

    let region: String?
    let nodeName: String?
    let workerId: String?

    var usesKernelCoW: Bool { memoryForkProfile == "kernel_cow_anon_v1" }

    var badge: String {
        for candidate in [region, nodeName, workerId] {
            guard let value = candidate?.trimmingCharacters(in: .whitespacesAndNewlines), !value.isEmpty,
                  value.caseInsensitiveCompare("local-worker") != .orderedSame else { continue }
            return String(value.prefix(8)).uppercased()
        }
        return usesKernelCoW ? "CoW" : "KVM"
    }

    var operationInProgress: Bool {
        blockedReasons?.contains("operation_in_progress") == true
    }

    var status: String {
        operationInProgress ? "Working…" : powerState.capitalized
    }

    var terminalArguments: [String] {
        ["ssh", "--", machineId]
    }

    var connectCommand: String {
        let safe = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-._"))
        let ref = name.isEmpty ? machineId : name
        let word = ref.unicodeScalars.allSatisfy(safe.contains) ? ref : CLI.shellWord(ref)
        return "sandboxctl connect " + (ref.hasPrefix("-") ? "-- " : "") + word
    }

    var canConnect: Bool {
        !operationInProgress && ["running", "standby", "hibernated"].contains(powerState)
            && capabilities?["access.managed_ssh"]?.status != "unsupported"
    }

    var canFork: Bool {
        switch powerState {
        case "running", "standby": return true
        case "unknown": return supports("state.independent_fork") || supports("state.clone_ready")
        default: return false
        }
    }

    var canSaveSnapshot: Bool {
        supports("state.checkpoint") || ["running", "standby", "stopped"].contains(powerState)
    }

    var website: URL? {
        guard let webUrl, webUrl.scheme == "https", let host = webUrl.host, !host.isEmpty,
              webUrl.user == nil, webUrl.password == nil, webUrl.query == nil, webUrl.fragment == nil,
              webUrl.path.isEmpty || webUrl.path == "/" else { return nil }
        return webUrl
    }

    var hasDesktop: Bool {
        guard let desktopProfile else { return false }
        return !desktopProfile.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    func consoleURL(at origin: URL) -> URL? { routeURL("machines", at: origin) }
    func desktopURL(at origin: URL) -> URL? { routeURL("desktop", at: origin) }

    private func routeURL(_ page: String, at origin: URL) -> URL? {
        // The web router applies encodeURIComponent to the ID within the fragment.
        let allowed = CharacterSet(charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()")
        guard !machineId.isEmpty, let id = machineId.addingPercentEncoding(withAllowedCharacters: allowed),
              let server = ConnectionInput.serverURL(origin.absoluteString) else { return nil }
        return URL(string: "/#/\(page)/\(id)", relativeTo: server)?.absoluteURL
    }

    func supports(_ key: String) -> Bool {
        guard let capability = capabilities?[key] else { return false }
        return capability.status.map { $0 == "supported" } ?? capability.supported
    }
}

struct Template: Decodable {
    struct Spec: Decodable {
        let bootMode: String?
    }

    let templateId: String
    let name: String
    let version: Int?
    let spec: Spec?

    var title: String { version.map { "\(name) · v\($0)" } ?? name }
}

private struct RuntimeProfile: Decodable {
    let runtimeInstanceId: String
    let workerId: String?
    let capabilities: [String: Machine.Capability]?

    var supportsSystem: Bool {
        guard let boot = capabilities?["boot.system"] else { return false }
        return !runtimeInstanceId.isEmpty && boot.supported && (boot.status == nil || boot.status == "supported")
    }
}

struct CLI {
    let executable: URL
    let options: [String]

    private static let profileEnvironment = [
        "SANDBOX_URL", "SANDBOX_TOKEN", "SANDBOX_CA_FILE", "SANDBOX_PROFILE", "SANDBOXCTL_CONFIG_DIR"
    ]

    func arguments(_ command: [String], at origin: URL?) -> [String] {
        options + (origin.map { ["--url", $0.absoluteString] } ?? []) + command
    }

    func terminalCommand(_ command: [String], at origin: URL? = nil) -> String {
        let invocation = ([executable.path] + arguments(command, at: origin)).map(Self.shellWord)
        return "unset " + Self.profileEnvironment.joined(separator: " ") + "\nexec " + invocation.joined(separator: " ")
    }

    static func shellWord(_ value: String) -> String {
        "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    func pair(_ code: String) throws {
        try run(["pair", code, "--no-open", "--no-ssh-config"], at: nil, timeout: 320)
    }

    func changeMachine(_ machine: Machine, command: [String], name: String?, at origin: URL) throws {
        var args = ["--strict-result"] + command
        if machine.revision > 0 { args += ["--revision", String(machine.revision)] }
        if machine.bindingGeneration > 0 { args += ["--generation", String(machine.bindingGeneration)] }
        args += ["--", machine.machineId]
        if let name { args.append(name) }
        try run(args, at: origin, timeout: 200)
    }

    func removeMachine(_ machine: Machine, at origin: URL) throws {
        let stopped = try stopMachineIfNeeded(machine, at: origin)
        try changeMachine(stopped, command: ["machines", "delete", "--yes"], name: nil, at: origin)
    }

    func rebootMachine(_ machine: Machine, at origin: URL) throws {
        guard machine.powerState == "running" else {
            throw CLIError(message: "Reboot requires a running machine.")
        }
        let stopped = try stopMachineIfNeeded(machine, at: origin)
        try changeMachine(stopped, command: ["machines", "cold-start"], name: nil, at: origin)
    }

    private func stopMachineIfNeeded(_ machine: Machine, at origin: URL) throws -> Machine {
        guard machine.revision > 0 else {
            throw CLIError(message: "Refresh to get the machine’s revision before continuing.")
        }
        if machine.powerState == "stopped" { return machine }
        try changeMachine(machine, command: ["machines", "stop"], name: nil, at: origin)
        let stopped: Machine = try read(["machines", "get", "--", machine.machineId], at: origin)
        guard stopped.machineId == machine.machineId, stopped.powerState == "stopped", stopped.revision > 0 else {
            throw CLIError(message: "Couldn’t verify the stopped machine and its revision. Refresh before continuing.")
        }
        return stopped
    }

    func createMachine(named name: String, template: Template, size: MachineSize, at origin: URL) throws {
        var command = ["--strict-result", "machines", "create", "--template", template.templateId] + size.arguments
        if let mode = template.spec?.bootMode, ["oci", "system"].contains(mode) {
            command += ["--boot-mode", mode]
            if mode == "system" {
                let profiles: [RuntimeProfile] = try list(["runtime-profiles"], at: origin)
                guard let runtime = profiles.first(where: \.supportsSystem) else {
                    throw CLIError(message: "No runtime on this server supports starting a System machine.")
                }
                command += ["--runtime-instance", runtime.runtimeInstanceId]
                if let worker = runtime.workerId, !worker.isEmpty, worker != "local-worker" {
                    command += ["--worker", worker]
                }
            }
        }
        try run(command + ["--", name], at: origin, timeout: 200)
    }

    func daemon(_ command: [String]) throws -> DaemonStatus {
        let status: DaemonStatus = try read(["daemon"] + command)
        guard status.ipcVersion == 1 else {
            throw CLIError(message: "The daemon reported an unsupported IPC version (\(status.ipcVersion)).")
        }
        return status
    }

    func read<Value: Decodable>(_ command: [String], at origin: URL? = nil) throws -> Value {
        let data = try run(command, at: origin)
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(Value.self, from: data)
    }

    func list<Value: Decodable>(_ command: [String], at origin: URL) throws -> [Value] {
        var items: [Value] = []
        var cursor = ""
        var seen = Set<String>()
        repeat {
            guard seen.insert(cursor).inserted else {
                throw CLIError(message: "The Platform returned a repeated page cursor.")
            }
            let page: Page<Value> = try read(command + ["--limit", "100", "--cursor", cursor], at: origin)
            items.append(contentsOf: page.items)
            cursor = page.nextCursor ?? ""
        } while !cursor.isEmpty
        return items
    }

    @discardableResult
    func run(_ command: [String], at origin: URL?, timeout: TimeInterval = 20) throws -> Data {
        let process = Process()
        process.executableURL = executable
        process.arguments = arguments(["--json"] + command, at: origin)
        var environment = ProcessInfo.processInfo.environment
        Self.profileEnvironment.forEach { environment.removeValue(forKey: $0) }
        process.environment = environment
        process.standardInput = FileHandle.nullDevice

        // Capture both streams independently so stderr cannot block a command
        // that returns a large JSON page on stdout.
        let manager = FileManager.default
        let scratch = manager.temporaryDirectory.appendingPathComponent("sandbox-menu-" + UUID().uuidString)
        try manager.createDirectory(at: scratch, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        defer { try? manager.removeItem(at: scratch) }
        let stdout = scratch.appendingPathComponent("stdout")
        let stderr = scratch.appendingPathComponent("stderr")
        try Data().write(to: stdout)
        try Data().write(to: stderr)
        let outHandle = try FileHandle(forWritingTo: stdout)
        defer { try? outHandle.close() }
        let errHandle = try FileHandle(forWritingTo: stderr)
        defer { try? errHandle.close() }
        process.standardOutput = outHandle
        process.standardError = errHandle

        try process.run()
        let deadline = DispatchWorkItem {
            if process.isRunning { process.terminate() }
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + timeout, execute: deadline)
        process.waitUntilExit()
        deadline.cancel()
        if process.terminationReason == .uncaughtSignal {
            throw CLIError(message: "The command timed out. Inspect its original operation before retrying a change.")
        }

        let result = try Data(contentsOf: stdout)
        if process.terminationStatus != 0 {
            throw CLIError.commandFailed(stderr: try Data(contentsOf: stderr), stdout: result,
                                         status: process.terminationStatus)
        }
        return result
    }
}

enum ConnectionInput {
    case code(String)
    case server(URL)

    init(_ input: String) throws {
        var words = input.split(whereSeparator: \.isWhitespace).map(String.init)
        if words.starts(with: ["sandboxctl", "pair"]) {
            words.removeFirst(2)
            if words.last == "--no-open" { words.removeLast() }
        }
        if words.count == 1, let value = words.first, value.hasPrefix("dfp1_"), value.count > 5 {
            self = .code(value)
        } else if let url = Self.serverURL(input) {
            self = .server(url)
        } else {
            throw CLIError(message: "Paste a Pair Code, a sandboxctl pair command, or the http(s) URL of your server.")
        }
    }

    static func serverURL(_ input: String) -> URL? {
        let value = input.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !value.contains(where: \.isWhitespace), let url = URL(string: value),
              ["http", "https"].contains(url.scheme?.lowercased()), let host = url.host, !host.isEmpty,
              url.user == nil, url.password == nil, url.query == nil, url.fragment == nil,
              url.path.isEmpty || url.path == "/" else { return nil }
        return url
    }
}

struct MachineSize: Equatable {
    let cpu: Int
    let memoryMib: Int

    static let standard = MachineSize(cpu: 2, memoryMib: 2048)
    static let presets = [
        MachineSize(cpu: 1, memoryMib: 512), MachineSize(cpu: 1, memoryMib: 1024),
        standard, MachineSize(cpu: 4, memoryMib: 4096),
        MachineSize(cpu: 4, memoryMib: 8192), MachineSize(cpu: 8, memoryMib: 16384)
    ]

    var title: String {
        Machine.Resources(cpuCount: cpu, memoryMib: memoryMib, storageGib: nil).description
    }
    var arguments: [String] {
        ["--cpu", String(cpu), "--memory-mib", String(memoryMib)]
    }
}

func suggestedMachineName(excluding existing: Set<String>) -> String {
    let adjectives = ["alpine", "amber", "brisk", "calm", "cobalt", "crisp", "eager", "floral",
                      "golden", "ivory", "misty", "quiet", "silver", "still", "velvet", "wild"]
    let nouns = ["aspen", "birch", "brook", "cedar", "cove", "dune", "fjord", "glade",
                 "grove", "harbor", "hollow", "meadow", "reef", "ridge", "summit", "willow"]
    let names = adjectives.flatMap { adjective in nouns.map { adjective + "-" + $0 } }
    if let name = names.filter({ !existing.contains($0) }).randomElement() { return name }
    let base = names.randomElement()!
    var suffix = 2
    while existing.contains("\(base)-\(suffix)") { suffix += 1 }
    return "\(base)-\(suffix)"
}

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
        return CLIError(message: "pock exited with status \(status).")
    }
}

private struct Page<Item: Decodable>: Decodable {
    let items: [Item]
    let nextCursor: String?
}

struct CLI: Sendable {
    let executable: URL
    let options: [String]

    private static let profileEnvironment = [
        "SANDBOX_URL", "SANDBOX_TOKEN", "SANDBOX_ORGANIZATION", "SANDBOX_CA_FILE", "SANDBOX_PROFILE", "SANDBOXCTL_CONFIG_DIR"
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
        try changeMachine(machine, command: ["machines", "reboot"], name: nil, at: origin)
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

    func templates(at origin: URL) throws -> [Template] {
        let templates: [Template] = try list(["templates", "list"], at: origin)
        return templates.sorted { first, second in
            let firstIsSystem = first.spec?.bootMode == "system"
            let secondIsSystem = second.spec?.bootMode == "system"
            if firstIsSystem != secondIsSystem { return firstIsSystem }
            return (first.version ?? 0) > (second.version ?? 0)
        }
    }

    func snapshots(at origin: URL) throws -> [MachineSnapshot] {
        try list(["snapshots", "list"], at: origin).filter { (item: MachineSnapshot) in item.canRestore }
    }

    func createMachine(named name: String, source: MachineCreateSource, at origin: URL) throws -> String? {
        var command = ["--strict-result", "machines", "create"]
        switch source {
        case .template(let template, let size):
            command += size.arguments
            if let template {
                command += ["--template", template.templateId]
                if let mode = template.spec?.bootMode { command += ["--boot-mode", mode] }
            }
        case .snapshot(let snapshot):
            command += ["--from-snapshot", snapshot.snapshotId]
        }
        let data = try run(command + ["--", name], at: origin, timeout: 200)
        struct Receipt: Decodable {
            struct Result: Decodable { let machineId: String? }
            let machineId: String?
            let result: Result?
        }
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let receipt = try? decoder.decode(Receipt.self, from: data)
        if let id = receipt?.machineId, !id.isEmpty { return id }
        return receipt?.result?.machineId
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
        if words.starts(with: ["pock", "pair"]) || words.starts(with: ["sandboxctl", "pair"]) {
            words.removeFirst(2)
            if words.last == "--no-open" { words.removeLast() }
        }
        if words.count == 1, let value = words.first, value.hasPrefix("dfp1_"), value.count > 5 {
            self = .code(value)
        } else if let url = Self.serverURL(input) {
            self = .server(url)
        } else {
            throw CLIError(message: "Paste a Pair Code, a pock pair command, or the http(s) URL of your server.")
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

struct MachineSize: Hashable, Sendable {
    let cpu: Int
    let memoryMib: Int

    static let standard = MachineSize(cpu: 2, memoryMib: 2048)
    static let presets = [
        MachineSize(cpu: 1, memoryMib: 512), MachineSize(cpu: 1, memoryMib: 1024),
        standard, MachineSize(cpu: 2, memoryMib: 4096), MachineSize(cpu: 4, memoryMib: 4096),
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

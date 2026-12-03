import AppKit

enum TerminalChoice: String, CaseIterable {
    case terminal, ghostty, iTerm2, custom

    var title: String {
        switch self {
        case .ghostty: return "Ghostty"
        case .iTerm2: return "iTerm2"
        case .terminal: return "Terminal"
        case .custom: return "Custom…"
        }
    }

    private var bundleID: String? {
        switch self {
        case .ghostty: return "com.mitchellh.ghostty"
        case .iTerm2: return "com.googlecode.iterm2"
        case .terminal: return "com.apple.Terminal"
        case .custom: return nil
        }
    }

    @MainActor
    var isRunning: Bool {
        guard let bundleID else { return false }
        return !NSRunningApplication.runningApplications(withBundleIdentifier: bundleID).isEmpty
    }

    @MainActor
    func application() throws -> URL {
        guard let bundleID, let application = NSWorkspace.shared.urlForApplication(withBundleIdentifier: bundleID) else {
            throw TerminalError(message: "\(title) could not be found.", offerTerminal: self != .terminal)
        }
        if self == .ghostty {
            let version = Bundle(url: application)?.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
            let parts = version?.split(separator: ".").prefix(2).compactMap { Int($0) } ?? []
            // Ghostty added AppleScript support in 1.3.
            guard parts.count == 2, parts[0] > 1 || (parts[0] == 1 && parts[1] >= 3) else {
                throw TerminalError(message: "Ghostty 1.3 or later is required. Found version \(version ?? "unknown").",
                                    offerTerminal: true)
            }
        }
        return application
    }

    func appleScript(_ command: String) -> String? {
        guard let bundleID else { return nil }
        let actions: String
        switch self {
        case .ghostty:
            actions = """
                set surfaceSettings to new surface configuration
                set command of surfaceSettings to \(command)
                set wait after command of surfaceSettings to true
                new window with configuration surfaceSettings
                """
        case .iTerm2:
            actions = "create window with default profile command \(command)"
        default:
            return nil
        }
        return """
            with timeout of 20 seconds
                tell application id "\(bundleID)"
                    \(actions)
                    activate
                end tell
            end timeout
            """
    }

    func launchArguments(for command: String, in app: URL) -> [String]? {
        switch self {
        case .ghostty:
            // Ghostty 1.3 lets AppKit open positional file paths after -e as extra windows.
            return ["--initial-window=true", "--window-save-state=never", "-e", "sh", "-c", "exec " + command]
        case .iTerm2:
            let version = Bundle(url: app)?.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
            guard let version, version.compare("3.5.3", options: .numeric) != .orderedAscending else { return nil }
            return ["--command=" + command]
        default:
            return nil
        }
    }
}

struct CustomTerminal {
    let executable: String
    let arguments: [String]

    static let scriptArgument = "{script}"

    func validatedURL() throws -> URL {
        let path = (executable as NSString).expandingTildeInPath
        var directory: ObjCBool = false
        guard path.hasPrefix("/"), !path.contains("\0"),
              FileManager.default.fileExists(atPath: path, isDirectory: &directory), !directory.boolValue,
              FileManager.default.isExecutableFile(atPath: path) else {
            throw TerminalError(message: "Choose an absolute path to an executable terminal launcher.",
                                offerTerminal: true)
        }
        guard arguments.filter({ $0 == Self.scriptArgument }).count == 1,
              arguments.allSatisfy({ !$0.contains("\0") }) else {
            throw TerminalError(message: "Add {script} as exactly one complete launcher argument.",
                                offerTerminal: true)
        }
        return URL(fileURLWithPath: path)
    }
}

struct TerminalError: LocalizedError {
    let message: String
    let offerTerminal: Bool
    var errorDescription: String? { message }
}

final class TerminalLauncher {
    @MainActor
    func open(_ choice: TerminalChoice, custom: CustomTerminal, command: String,
              completion: @escaping @MainActor @Sendable (Result<Void, Error>) -> Void) {
        let manager = FileManager.default
        let directory = manager.temporaryDirectory.appendingPathComponent("sandbox-terminal-" + UUID().uuidString)
        let script = directory.appendingPathComponent("Sandbox.command")
        let finish: @Sendable (Result<Void, Error>) -> Void = { result in
            if case .failure = result { try? FileManager.default.removeItem(at: directory) }
            DispatchQueue.main.async { completion(result) }
        }
        do {
            let executable = try choice == .custom ? custom.validatedURL() : choice.application()
            try manager.createDirectory(at: directory, withIntermediateDirectories: false,
                                        attributes: [.posixPermissions: 0o700])
            let runner = """
                #!/bin/sh
                /bin/rm -f "$0"
                /bin/rmdir "$(/usr/bin/dirname "$0")" 2>/dev/null || true
                \(command)

                """
            try runner.write(to: script, atomically: true, encoding: .utf8)
            try manager.setAttributes([.posixPermissions: 0o700], ofItemAtPath: script.path)

            switch choice {
            case .custom:
                let process = Process()
                process.executableURL = executable
                process.arguments = custom.arguments.map { $0 == CustomTerminal.scriptArgument ? script.path : $0 }
                process.standardInput = FileHandle.nullDevice
                process.standardOutput = FileHandle.nullDevice
                process.standardError = FileHandle.nullDevice
                try process.run()
                finish(Result {})
            case .terminal, .ghostty, .iTerm2:
                let command = "/bin/sh " + CLI.shellWord(script.path)
                if choice != .terminal && choice.isRunning {
                    finish(Result { try Self.runAppleScript(for: choice, command: command) })
                } else {
                    let config = NSWorkspace.OpenConfiguration()
                    let didOpen: @Sendable (NSRunningApplication?, Error?) -> Void = { _, error in
                        if let error {
                            finish(.failure(TerminalError(message: "\(choice.title): \(error.localizedDescription)",
                                                          offerTerminal: choice != .terminal)))
                        } else {
                            finish(.success(()))
                        }
                    }
                    if let arguments = choice.launchArguments(for: command, in: executable) {
                        config.createsNewApplicationInstance = true
                        config.arguments = arguments
                        NSWorkspace.shared.openApplication(at: executable, configuration: config, completionHandler: didOpen)
                    } else {
                        // Terminal and older iTerm2 releases accept executable .command documents.
                        NSWorkspace.shared.open([script], withApplicationAt: executable, configuration: config, completionHandler: didOpen)
                    }
                }
            }
            // The script removes itself when executed. Also expire a script the terminal never starts.
            DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + .seconds(300)) {
                try? FileManager.default.removeItem(at: directory)
            }
        } catch {
            finish(.failure(error))
        }
    }

    @MainActor
    private static func runAppleScript(for choice: TerminalChoice, command: String) throws {
        let literal = "\"" + command.replacingOccurrences(of: "\\", with: "\\\\")
            .replacingOccurrences(of: "\"", with: "\\\"") + "\""
        guard let source = choice.appleScript(literal), let script = NSAppleScript(source: source) else {
            throw TerminalError(message: "Couldn't prepare \(choice.title) Automation.", offerTerminal: true)
        }
        var info: NSDictionary?
        _ = script.executeAndReturnError(&info)
        guard let info else { return }
        let code = (info[NSAppleScript.errorNumber] as? NSNumber)?.intValue
        let detail = (info[NSAppleScript.errorMessage] as? String) ?? "AppleScript returned an unknown error."
        if choice == .ghostty, detail.contains("macos-applescript") {
            throw TerminalError(message: "Ghostty has AppleScript disabled. Set macos-applescript = true in Ghostty’s settings.",
                                offerTerminal: true)
        }
        if code == -1743 || code == -1744 {
            throw TerminalError(message: "Allow Sandbox Menu to control \(choice.title) in System Settings › Privacy & Security › Automation.",
                                offerTerminal: true)
        }
        throw TerminalError(message: "\(choice.title): \(detail)", offerTerminal: true)
    }
}

import Foundation

struct Profile: Decodable, Equatable, Sendable {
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

struct DaemonStatus: Decodable, Sendable {
    let ipcVersion: Int
    let profile: String
    let saved: Bool
    let origin: URL?
    let deviceId: String?
    let running: Bool
    let sshSyncEnabled: Bool
    let bridgeEnabled: Bool
    let browserEnabled: Bool?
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

struct DeviceList: Decodable, Sendable {
    struct Device: Decodable, Sendable {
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

struct Machine: Decodable, Equatable, Sendable {
    struct Capability: Decodable, Equatable, Sendable {
        let supported: Bool
        let status: String?
    }

    struct Resources: Decodable, Equatable, Sendable {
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

    var connectCommand: String {
        let safe = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-._"))
        let ref = name.isEmpty ? machineId : name
        let word = ref.unicodeScalars.allSatisfy(safe.contains) ? ref : CLI.shellWord(ref)
        return "pock connect " + (ref.hasPrefix("-") ? "-- " : "") + word
    }

    var canConnect: Bool {
        !operationInProgress && ["running", "standby", "hibernated"].contains(powerState)
            && capabilities?["access.managed_ssh"]?.status != "unsupported"
    }

    var canFork: Bool {
        switch powerState {
        case "running", "standby": return true
        case "hibernated", "stopped", "unknown":
            return supports("state.dormant_fork") || supports("state.independent_fork") || supports("state.clone_ready")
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

struct Template: Decodable, Hashable, Sendable {
    struct Spec: Decodable, Hashable, Sendable {
        let bootMode: String?
    }

    let templateId: String
    let name: String
    let version: Int?
    let spec: Spec?

    var title: String { version.map { "\(name) · v\($0)" } ?? name }
}

struct MachineSnapshot: Decodable, Sendable {
    struct Version: Decodable, Sendable {
        let name: String
        let current: Bool
    }

    struct Product: Decodable, Sendable {
        struct Spec: Decodable, Sendable { let size: Machine.Resources? }
        let spec: Spec
    }

    struct Manifest: Decodable, Sendable { let productSpecCapture: Product? }

    struct CaptureSummary: Decodable, Sendable {
        struct Configuration: Decodable, Sendable {
            struct Spec: Decodable, Sendable { let resources: Machine.Resources? }
            let spec: Spec?
        }
        let configuration: Configuration
    }

    let snapshotId: String
    let snapshotVersion: Version?
    let label: String?
    let createdAt: String?
    let state: String
    let captureMode: String?
    let taskContent: String?
    let residency: String?
    let captureSummary: CaptureSummary?
    let manifest: Manifest?

    var canRestore: Bool { state == "ready" && (captureMode == "vm" || taskContent == "clean") }
    private var displayName: String? {
        [snapshotVersion?.name, label].compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
            .first { !$0.isEmpty }
    }
    private var savedTime: String? {
        guard let createdAt else { return nil }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = formatter.date(from: createdAt) { return date.formatted(date: .abbreviated, time: .standard) }
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: createdAt)?.formatted(date: .abbreviated, time: .standard)
    }
    var displayVersion: String? {
        guard let snapshotVersion else { return nil }
        if let savedTime { return snapshotVersion.current ? "Current · \(savedTime)" : savedTime }
        return snapshotVersion.current ? "Current" : nil
    }

    static func menuTitles(for items: [Self]) -> [String: String] {
        let nameCounts = Dictionary(grouping: items, by: { $0.displayName ?? "Snapshot" }).mapValues(\.count)
        let titles = items.map { item in
            let name = item.displayName ?? "Snapshot"
            let time = item.displayName == nil || nameCounts[name, default: 0] > 1 ? item.savedTime : nil
            let title = time.map { "\(name) · \($0)" } ?? name
            return item.residency == "remote" ? "\(title) (Archived)" : title
        }
        let counts = Dictionary(grouping: titles, by: { $0 }).mapValues(\.count)
        var ordinals: [String: Int] = [:]
        var labels: [String: String] = [:]
        for (item, title) in zip(items, titles) {
            ordinals[title, default: 0] += 1
            labels[item.snapshotId] = counts[title, default: 0] == 1 ? title : "\(title) (\(ordinals[title, default: 0]))"
        }
        return labels
    }
    var size: String? {
        let resources = captureSummary?.configuration.spec?.resources ?? manifest?.productSpecCapture?.spec.size
        var details = resources?.description ?? ""
        if let disk = resources?.storageGib, disk > 0 {
            if !details.isEmpty { details += " · " }
            details += "\(disk) GiB disk"
        }
        return details.isEmpty ? nil : details
    }
}

enum MachineCreateSource: Sendable {
    case template(Template?, MachineSize)
    case snapshot(MachineSnapshot)
}

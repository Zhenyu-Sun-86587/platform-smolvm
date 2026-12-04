import AppKit
import ApplicationServices
import SwiftUI

private struct Fixture: Decodable {
    let fixtureId: String
    let chosenSnapshotId: String
    let items: [MachineSnapshot]

    static func load() throws -> Self {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(Self.self, from: Data(contentsOf: fixturePath("SDK_MENU_INPUT")))
    }

    var historical: MachineSnapshot? {
        items.first { $0.snapshotId == chosenSnapshotId && $0.snapshotVersion?.current == false }
    }
}

private func fixturePath(_ name: String) throws -> URL {
    guard let value = ProcessInfo.processInfo.environment[name] else {
        throw CLIError(message: "Missing \(name)")
    }
    return URL(fileURLWithPath: value)
}

private func log(_ text: String) {
    FileHandle.standardOutput.write(Data((text + "\n").utf8))
}

@MainActor
private final class SnapshotMenuApp: NSObject {
    private let store = MenuStore()
    private let statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let popover = NSPopover()

    func run() async throws {
        guard let button = statusItem.button else { throw CLIError(message: "Missing status item") }
        let controller = NSHostingController(rootView: MenuPanelView(store: store, onOpenSettings: {}))
        controller.sizingOptions = [.preferredContentSize]
        popover.contentViewController = controller
        popover.behavior = .applicationDefined
        popover.animates = false
        button.title = "Snapshot Menu Test"
        button.target = self
        button.action = #selector(openPopover(_:))

        store.refresh()
        try await until("signed-in inventory") { self.store.signedIn && self.store.inventoryAvailable && self.store.busy == nil }
        button.performClick(nil)
        try await until("visible menu popover") { self.popover.isShown && controller.view.window?.isVisible == true }
        log("Status popover visible; signedIn=\(store.signedIn), inventoryAvailable=\(store.inventoryAvailable), busy=\(store.busy ?? "none")")
        let receipt = try fixturePath("SDK_MENU_RECEIPT")
        try await until("create command completion", seconds: 90) {
            self.store.page == .machines && self.store.busy == nil && FileManager.default.fileExists(atPath: receipt.path)
        }
        log("Rendered menu completed the recorded sandboxctl call")
    }

    @objc private func openPopover(_ sender: NSStatusBarButton) {
        NSApp.activate()
        popover.show(relativeTo: sender.bounds, of: sender, preferredEdge: .minY)
        popover.contentViewController?.view.window?.makeKey()
    }

    private func until(_ phase: String, seconds: Int = 10, _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(seconds)
        repeat {
            if let failure = store.inlineError { throw CLIError(message: "\(phase): \(failure.message)") }
            if condition() { return }
            try await Task.sleep(for: .milliseconds(50))
        } while ContinuousClock.now < deadline
        throw CLIError(message: "\(phase) timed out; page=\(store.page), busy=\(store.busy ?? "none")")
    }
}

/// A second process reads the app's actual Accessibility tree. The SwiftUI
/// process stays in its normal event loop while macOS services these requests.
private struct SnapshotMenuAX {
    let application: AXUIElement

    func run() throws {
        let fixture = try Fixture.load()
        guard fixture.items.count == 2, let chosen = fixture.historical,
              let version = chosen.displayVersion, let size = chosen.size,
              let title = MachineSnapshot.menuTitles(for: fixture.items)[chosen.snapshotId] else {
            throw CLIError(message: "Expected a fixed historical version and its captured resources")
        }
        let trusted = AXIsProcessTrusted()
        log("macOS Accessibility driver: trusted=\(trusted)")
        _ = AXUIElementSetMessagingTimeout(application, 2)

        var lastStatus: AXError = .success
        let deadline = ContinuousClock.now + .seconds(12)
        repeat {
            var value: CFTypeRef?
            lastStatus = AXUIElementCopyAttributeValue(application, kAXRoleAttribute as CFString, &value)
            if lastStatus == .success { break }
            if lastStatus == .apiDisabled { break }
            Thread.sleep(forTimeInterval: 0.15)
        } while ContinuousClock.now < deadline
        guard lastStatus == .success else {
            throw CLIError(message: "Cannot read app Accessibility role: AXError=\(lastStatus.rawValue), trusted=\(trusted)")
        }

        try press("New machine")
        _ = try find("Snapshot source control") { labels($0).contains("Snapshot") && actions($0).contains(kAXPressAction) }
        try press("Snapshot")
        let picker = try find("snapshot picker") {
            labels($0).contains("Choose a snapshot") && actions($0).contains(kAXPressAction)
        }
        try activate(picker, label: "Choose a snapshot")
        let choice = try find("historical snapshot option", including: [picker]) {
            labels($0).contains(title) && actions($0).contains(kAXPressAction)
        }
        try activate(choice, label: title)
        _ = try find("selected historical version on screen") { labels($0).contains(version) }
        _ = try find("captured resources on screen") { labels($0).contains(size) }
        log("Displayed historical snapshot \(chosen.snapshotId), version \(version), size \(size)")
        try press("Create machine")
        log("Pressed Create machine for fixture \(fixture.fixtureId)")
    }

    private func press(_ label: String) throws {
        let button = try find(label) { labels($0).contains(label) && actions($0).contains(kAXPressAction) }
        try activate(button, label: label)
    }

    private func activate(_ item: AXUIElement, label: String) throws {
        let enabled = value(item, kAXEnabledAttribute) as? Bool
        let role = value(item, kAXRoleAttribute) as? String ?? "unknown"
        log("AX control \(label): role=\(role), enabled=\(enabled.map(String.init) ?? "unreported"), actions=\(actions(item))")
        guard enabled != false else { throw CLIError(message: "\(label) was disabled in the rendered menu") }
        let status = AXUIElementPerformAction(item, kAXPressAction as CFString)
        guard status == .success else { throw CLIError(message: "Press \(label) failed: AXError=\(status.rawValue)") }
    }

    private func find(_ phase: String, including extra: [AXUIElement] = [],
                      matching condition: (AXUIElement) -> Bool) throws -> AXUIElement {
        let deadline = ContinuousClock.now + .seconds(12)
        var latest: [AXUIElement] = []
        repeat {
            latest = elements(from: [application] + extra)
            if let item = latest.first(where: condition) { return item }
            Thread.sleep(forTimeInterval: 0.15)
        } while ContinuousClock.now < deadline
        let report = latest.prefix(80).map {
            let role = value($0, kAXRoleAttribute) as? String ?? "?"
            let enabled = (value($0, kAXEnabledAttribute) as? Bool).map(String.init) ?? "-"
            return "\(role) enabled=\(enabled) \(labels($0)) \(actions($0))"
        }
        throw CLIError(message: "\(phase) absent from the rendered Accessibility tree: \(report)")
    }

    private func elements(from roots: [AXUIElement]) -> [AXUIElement] {
        var pending = roots
        var result: [AXUIElement] = []
        while let item = pending.popLast(), result.count < 200 {
            guard !result.contains(where: { CFEqual(item, $0) }) else { continue }
            result.append(item)
            for attribute in [kAXChildrenAttribute, kAXChildrenInNavigationOrderAttribute, kAXVisibleChildrenAttribute,
                              kAXContentsAttribute, kAXWindowsAttribute] {
                pending.append(contentsOf: value(item, attribute) as? [AXUIElement] ?? [])
            }
            for attribute in [kAXFocusedWindowAttribute, kAXFocusedUIElementAttribute, kAXMenuBarAttribute] {
                if let child = value(item, attribute), CFGetTypeID(child) == AXUIElementGetTypeID() {
                    pending.append(child as! AXUIElement)
                }
            }
        }
        return result
    }

    private func value(_ item: AXUIElement, _ attribute: String) -> CFTypeRef? {
        var result: CFTypeRef?
        return AXUIElementCopyAttributeValue(item, attribute as CFString, &result) == .success ? result : nil
    }

    private func labels(_ item: AXUIElement) -> [String] {
        [kAXTitleAttribute, kAXDescriptionAttribute, kAXValueAttribute, kAXHelpAttribute].compactMap {
            value(item, $0) as? String
        }
    }

    private func actions(_ item: AXUIElement) -> [String] {
        var names: CFArray?
        guard AXUIElementCopyActionNames(item, &names) == .success else { return [] }
        return names as? [String] ?? []
    }
}

@main
@MainActor
private enum TestSnapshotMenuLive {
    static func main() {
        let args = CommandLine.arguments
        if args.count == 3 && args[1] == "--drive-ax", let pid = Int32(args[2]) {
            do {
                try SnapshotMenuAX(application: AXUIElementCreateApplication(pid)).run()
                exit(EXIT_SUCCESS)
            } catch {
                fail(error)
            }
        }
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        Task { @MainActor in
            do {
                try await SnapshotMenuApp().run()
                exit(EXIT_SUCCESS)
            } catch {
                fail(error)
            }
        }
        app.run()
    }

    private static func fail(_ error: Error) -> Never {
        FileHandle.standardError.write(Data("Snapshot menu: \(error.localizedDescription)\n".utf8))
        exit(EXIT_FAILURE)
    }
}

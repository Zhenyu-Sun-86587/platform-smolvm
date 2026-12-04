import AppKit
import SwiftUI

private struct Fixture: Decodable {
    let fixtureId: String
    let chosenSnapshotId: String
    let items: [MachineSnapshot]
}

@MainActor
private final class SnapshotMenuTest: NSObject {
    let store = MenuStore()
    private let statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let popover = NSPopover()

    func run() async throws {
        let input = try path("SDK_MENU_INPUT")
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let fixture = try decoder.decode(Fixture.self, from: Data(contentsOf: input))
        guard fixture.items.count == 2,
              let chosen = fixture.items.first(where: { $0.snapshotId == fixture.chosenSnapshotId }),
              chosen.snapshotVersion?.current == false,
              let version = chosen.displayVersion, let size = chosen.size,
              let title = MachineSnapshot.menuTitles(for: fixture.items)[chosen.snapshotId],
              let button = statusItem.button else {
            throw problem("Expected a historical snapshot, its captured resources and a status item")
        }

        let controller = NSHostingController(rootView: MenuPanelView(store: store, onOpenSettings: {}))
        controller.sizingOptions = [.preferredContentSize]
        popover.contentViewController = controller
        popover.behavior = .applicationDefined
        popover.animates = false
        button.title = "Snapshot Menu Test"
        button.target = self
        button.action = #selector(openPopover(_:))

        store.refresh()
        try await until("signed-in inventory") { self.store.signedIn && self.store.inventoryAvailable }
        button.performClick(nil)
        try await until("visible menu popover") { self.popover.isShown && controller.view.window != nil }
        try await until("New machine button") { self.press("New machine", in: controller.view) }
        try await until("template loading finished") { self.store.page == .create && self.store.busy == nil }
        try await until("Snapshot source segment") { self.selectSource(in: controller.view) }
        try await until("two fixed snapshots") { self.store.snapshots.count == 2 && self.store.busy == nil }
        try await selectSnapshot(title, in: controller.view)
        try await until("visible historical version and size") {
            let labels = Set(self.elements(from: [controller.view]).flatMap(self.labels))
            return labels.contains(version) && labels.contains(size)
        }
        print("Displayed historical snapshot \(chosen.snapshotId), version \(version), size \(size)")
        try await until("Create machine button") { self.press("Create machine", in: controller.view) }
        try await until("create command completion") { self.store.page == .machines && self.store.busy == nil }
        let receipt = try path("SDK_MENU_RECEIPT")
        guard FileManager.default.fileExists(atPath: receipt.path) else {
            throw problem("CLI process did not save an argv receipt")
        }
        print("Recorded sandboxctl argv for fixture \(fixture.fixtureId)")
    }

    @objc private func openPopover(_ sender: NSStatusBarButton) {
        popover.show(relativeTo: sender.bounds, of: sender, preferredEdge: .minY)
    }

    private func path(_ name: String) throws -> URL {
        guard let value = ProcessInfo.processInfo.environment[name] else { throw problem("Missing \(name)") }
        return URL(fileURLWithPath: value)
    }

    private func problem(_ description: String) -> CLIError {
        CLIError(message: description)
    }

    private func until(_ phase: String, _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        repeat {
            if let failure = store.inlineError { throw problem("\(phase): \(failure.message)") }
            if condition() { return }
            try await Task.sleep(for: .milliseconds(50))
        } while ContinuousClock.now < deadline
        let roots = NSApp.windows.compactMap(\.contentView)
        let labels = Set(elements(from: roots).flatMap(self.labels)).sorted()
        throw problem("\(phase) timed out. Rendered controls: \(labels)")
    }

    private func elements(from roots: [NSObject]) -> [NSObject] {
        var pending = roots
        var seen = Set<ObjectIdentifier>()
        var result: [NSObject] = []
        while let item = pending.popLast() {
            guard seen.insert(ObjectIdentifier(item)).inserted else { continue }
            result.append(item)
            if let view = item as? NSView { pending.append(contentsOf: view.subviews) }
            let children = accessibilityValue(item, "accessibilityChildren") as? [NSObject] ?? []
            pending.append(contentsOf: children)
        }
        return result
    }

    private func accessibilityValue(_ item: NSObject, _ property: String) -> Any? {
        let selector = NSSelectorFromString(property)
        guard item.responds(to: selector) else { return nil }
        return item.perform(selector)?.takeUnretainedValue()
    }

    private func labels(_ item: NSObject) -> [String] {
        ["accessibilityTitle", "accessibilityLabel", "accessibilityValue"].compactMap {
            accessibilityValue(item, $0) as? String
        }
    }

    private func activate(_ item: NSObject) -> Bool {
        let selector = NSSelectorFromString("accessibilityPerformPress")
        guard item.responds(to: selector), let implementation = item.method(for: selector) else { return false }
        typealias Press = @convention(c) (NSObject, Selector) -> ObjCBool
        return unsafeBitCast(implementation, to: Press.self)(item, selector).boolValue
    }

    private func press(_ label: String, in root: NSView) -> Bool {
        elements(from: [root]).contains { item in
            if let button = item as? NSButton, button.title == label, button.isEnabled {
                button.performClick(nil)
                return true
            }
            return labels(item).contains(label) && activate(item)
        }
    }

    private func selectSource(in root: NSView) -> Bool {
        for item in elements(from: [root]) {
            if let control = item as? NSSegmentedControl, control.isEnabled,
               let index = (0..<control.segmentCount).first(where: { control.label(forSegment: $0) == "Snapshot" }),
               let action = control.action {
                control.setSelected(true, forSegment: index)
                return NSApp.sendAction(action, to: control.target, from: control)
            }
        }
        return press("Snapshot", in: root)
    }

    private func selectSnapshot(_ title: String, in root: NSView) async throws {
        for item in elements(from: [root]) {
            if let control = item as? NSPopUpButton, control.isEnabled,
               let index = control.itemTitles.firstIndex(of: title), let action = control.action {
                control.selectItem(at: index)
                if NSApp.sendAction(action, to: control.target, from: control) { return }
            }
        }
        // A SwiftUI menu can expose virtual accessibility items instead of an NSControl.
        try await until("snapshot choices") { elements(from: [root]).contains { labels($0).contains("Choose a snapshot") } }
        let chooser = Task { @MainActor in
            try await self.until("historical item in the open picker") {
                NSApp.windows.compactMap(\.contentView).contains { self.press(title, in: $0) }
            }
        }
        // Post Escape if AppKit enters a tracking loop and the virtual item cannot be pressed.
        let escape = Timer(timeInterval: 11, repeats: false) { _ in
            MainActor.assumeIsolated {
                if let key = NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: [], timestamp: 0,
                                              windowNumber: 0, context: nil, characters: "\u{1b}",
                                              charactersIgnoringModifiers: "\u{1b}", isARepeat: false, keyCode: 53) {
                    NSApp.postEvent(key, atStart: true)
                }
            }
        }
        RunLoop.main.add(escape, forMode: .eventTracking)
        defer { escape.invalidate(); chooser.cancel() }
        guard press("Choose a snapshot", in: root) else { throw problem("Could not open snapshot choices") }
        try await chooser.value
    }
}

@main
@MainActor
private enum TestSnapshotMenuLive {
    static func main() {
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        Task { @MainActor in
            do {
                try await SnapshotMenuTest().run()
                exit(EXIT_SUCCESS)
            } catch {
                FileHandle.standardError.write(Data("Snapshot menu: \(error.localizedDescription)\n".utf8))
                exit(EXIT_FAILURE)
            }
        }
        app.run()
    }
}

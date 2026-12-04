import AppKit
import SwiftUI
import Vision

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
        try await until("New machine button") {
            self.press("New machine", in: controller.view) || self.clickRenderedText("+", in: controller.view)
        }
        try await until("template loading finished") { self.store.page == .create && self.store.busy == nil }
        try await until("Snapshot source segment") { self.selectSource(in: controller.view) }
        try await until("two fixed snapshots") { self.store.snapshots.count == 2 && self.store.busy == nil }
        guard let index = store.snapshots.firstIndex(where: { $0.snapshotId == chosen.snapshotId }) else {
            throw problem("The fixed snapshot is missing from the menu inventory")
        }
        try await selectSnapshot(title, at: index, in: controller.view)
        try await until("visible historical version and size") {
            let labels = Set(self.elements(from: [controller.view]).flatMap(self.labels))
            if labels.contains(version) && labels.contains(size) { return true }
            let visible = self.recognizedText(in: controller.view).compactMap { $0.topCandidates(1).first?.string }
            let displayed = self.normalized(visible.joined(separator: " "))
            return displayed.contains(self.normalized(version)) && displayed.contains(self.normalized(size))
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
        NSApp.activate()
        popover.show(relativeTo: sender.bounds, of: sender, preferredEdge: .minY)
        popover.contentViewController?.view.window?.makeKey()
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
            if condition() {
                print("Menu phase reached: \(phase)")
                return
            }
            try await Task.sleep(for: .milliseconds(50))
        } while ContinuousClock.now < deadline
        let roots = NSApp.windows.compactMap(\.contentView)
        let labels = Set(elements(from: roots).flatMap(self.labels)).sorted()
        let popoverView = popover.contentViewController?.view
        let rendered = popoverView.map {
            recognizedText(in: $0).compactMap { $0.topCandidates(1).first?.string }
        } ?? []
        throw problem("\(phase) timed out. Accessibility labels: \(labels). Visible text: \(rendered)")
    }

    private func elements(from roots: [NSObject]) -> [NSObject] {
        var pending = roots
        var seen = Set<ObjectIdentifier>()
        var result: [NSObject] = []
        while let item = pending.popLast() {
            guard seen.insert(ObjectIdentifier(item)).inserted else { continue }
            result.append(item)
            if let view = item as? NSView { pending.append(contentsOf: view.subviews) }
            for name in ["accessibilityChildren", "accessibilityChildrenInNavigationOrder", "accessibilityVisibleChildren"] {
                pending.append(contentsOf: accessibilityValue(item, name) as? [NSObject] ?? [])
            }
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
        let pressed = elements(from: [root]).contains { item in
            if let button = item as? NSButton, button.title == label, button.isEnabled {
                button.performClick(nil)
                return true
            }
            return labels(item).contains(label) && activate(item)
        }
        return pressed || clickRenderedText(label, in: root)
    }

    private func normalized(_ content: String) -> String {
        String(content.lowercased().filter { $0.isLetter || $0.isNumber })
    }

    private func recognizedText(in root: NSView) -> [VNRecognizedTextObservation] {
        root.layoutSubtreeIfNeeded()
        let bounds = root.bounds
        guard !bounds.isEmpty, let bitmap = root.bitmapImageRepForCachingDisplay(in: bounds) else { return [] }
        root.cacheDisplay(in: bounds, to: bitmap)
        guard let image = bitmap.cgImage else { return [] }
        let request = VNRecognizeTextRequest()
        request.recognitionLevel = .accurate
        request.usesLanguageCorrection = false
        do {
            try VNImageRequestHandler(cgImage: image, options: [:]).perform([request])
            return request.results ?? []
        } catch {
            return []
        }
    }

    private func clickRenderedText(_ text: String, in root: NSView) -> Bool {
        guard let window = root.window else { return false }
        for observation in recognizedText(in: root) {
            guard let candidate = observation.topCandidates(1).first,
                  let range = candidate.string.range(of: text, options: [.caseInsensitive]) else { continue }
            // The segmented control may be read as a single "Template Snapshot"
            // observation. Click the letters for the requested segment only.
            let word = try? candidate.boundingBox(for: range)
            let rect = word?.boundingBox ?? observation.boundingBox
            let bounds = root.bounds
            let point = NSPoint(x: bounds.minX + rect.midX * bounds.width,
                                y: bounds.minY + (root.isFlipped ? 1 - rect.midY : rect.midY) * bounds.height)
            let location = root.convert(point, to: nil)
            let target = root.hitTest(root.superview?.convert(point, from: root) ?? point)
            print("Click \(text) in frame \(bounds) at window point \(location); hit \(String(describing: target.map { type(of: $0) }))")
            sendClick(at: location, to: window)
            return true
        }
        return false
    }

    private func sendClick(at location: NSPoint, to window: NSWindow) {
        // Send the down event directly to the actual popover window. Queue the
        // up event first so an AppKit control can consume it while mouse tracking.
        func mouse(_ kind: NSEvent.EventType) -> NSEvent? {
            NSEvent.mouseEvent(with: kind, location: location, modifierFlags: [],
                               timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                               context: nil, eventNumber: 1, clickCount: 1, pressure: kind == .leftMouseUp ? 0 : 1)
        }
        guard let down = mouse(.leftMouseDown), let up = mouse(.leftMouseUp) else { return }
        // Dispatch after callers can install timers for picker menu tracking.
        Task { @MainActor in
            window.makeKey()
            if let move = mouse(.mouseMoved) { window.sendEvent(move) }
            NSApp.postEvent(up, atStart: true)
            window.sendEvent(down)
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

    private func selectSnapshot(_ title: String, at index: Int, in root: NSView) async throws {
        for item in elements(from: [root]) {
            if let control = item as? NSPopUpButton, control.isEnabled,
               let choice = control.itemTitles.firstIndex(of: title), let action = control.action {
                control.selectItem(at: choice)
                if NSApp.sendAction(action, to: control.target, from: control) { return }
            }
        }
        guard let window = root.window else { throw problem("Snapshot picker has no visible window") }
        // In a SwiftUI-backed pop-up the placeholder is the initial item.
        // Open the actual picker and feed its keyboard navigation after it begins tracking.
        let navigation = Timer(timeInterval: 0.35, repeats: false) { _ in
            MainActor.assumeIsolated {
                for _ in 0...index {
                    self.postKey(125, characters: "\u{f701}", to: window)
                }
                self.postKey(36, characters: "\r", to: window)
            }
        }
        try await until("snapshot picker button") {
            guard self.clickRenderedText("Choose a snapshot", in: root) else { return false }
            navigation.fireDate = Date(timeIntervalSinceNow: 0.35)
            RunLoop.main.add(navigation, forMode: .common)
            RunLoop.main.add(navigation, forMode: .eventTracking)
            return true
        }
        defer { navigation.invalidate() }
        try await until("chosen snapshot title") {
            self.elements(from: [root]).flatMap(self.labels).contains(title) ||
                self.recognizedText(in: root).contains {
                    guard let label = $0.topCandidates(1).first?.string else { return false }
                    return self.normalized(label).contains(self.normalized(title))
                }
        }
    }

    private func postKey(_ code: UInt16, characters: String, to window: NSWindow) {
        for kind in [NSEvent.EventType.keyDown, .keyUp] {
            if let event = NSEvent.keyEvent(with: kind, location: .zero, modifierFlags: [],
                                         timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                                         context: nil, characters: characters, charactersIgnoringModifiers: characters,
                                         isARepeat: false, keyCode: code) {
                NSApp.postEvent(event, atStart: false)
            }
        }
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

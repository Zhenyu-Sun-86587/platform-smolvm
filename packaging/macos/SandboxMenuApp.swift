import AppKit
import Combine
import SwiftUI

@main
@MainActor
final class SandboxMenuApp: NSObject, NSApplicationDelegate, NSPopoverDelegate {
    private let store = MenuStore.shared
    private var statusItem: NSStatusItem?
    private lazy var popover = makePopover()
    private var settingsWindow: NSWindow?
    private var timer: Timer?
    private var cancellable: AnyCancellable?

    static func main() {
        let app = NSApplication.shared
        let delegate = SandboxMenuApp()
        app.delegate = delegate
        withExtendedLifetime(delegate) {
            app.run()
        }
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
        // Use AppKit's NSStatusItem + NSPopover shell to host the native SwiftUI
        // views reliably on macOS 13–26 (avoids SwiftUI MenuBarExtra isInserted
        // and HStack label visibility regressions on macOS 15/26).
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let button = item.button {
            button.target = self
            button.action = #selector(togglePopover(_:))
            button.sendAction(on: [.leftMouseUp, .rightMouseUp])
        }
        statusItem = item
        updateStatusItem()

        cancellable = store.objectWillChange
            .receive(on: RunLoop.main)
            .sink { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.updateStatusItem()
                }
            }

        let center = DistributedNotificationCenter.default()
        center.addObserver(self, selector: #selector(showIcon), name: .init("org.smolvm.sandbox-menu.show"),
                           object: nil, suspensionBehavior: .deliverImmediately)
        center.addObserver(self, selector: #selector(hideIcon), name: .init("org.smolvm.sandbox-menu.hide"),
                           object: nil, suspensionBehavior: .deliverImmediately)

        let timer = Timer(timeInterval: 10, target: self, selector: #selector(poll), userInfo: nil, repeats: true)
        RunLoop.main.add(timer, forMode: .common)
        self.timer = timer
        store.refresh()
    }

    private func makePopover() -> NSPopover {
        let popover = NSPopover()
        popover.behavior = .transient
        popover.animates = true
        popover.delegate = self
        let root = MenuPanelView(store: store, onOpenSettings: { [weak self] in
            self?.openSettings()
        })
        let controller = NSHostingController(rootView: root)
        controller.sizingOptions = [.preferredContentSize]
        popover.contentViewController = controller
        return popover
    }

    private func activateApp() {
        if #available(macOS 14.0, *) { NSApp.activate() }
        else { NSApp.activate(ignoringOtherApps: true) }
    }

    private func updateStatusItem() {
        guard let item = statusItem else { return }
        item.isVisible = store.menuBarIconVisible
        if !store.menuBarIconVisible && popover.isShown {
            popover.performClose(nil)
        }
        guard let button = item.button else { return }
        let image = store.brandIcon ?? NSImage(systemSymbolName: "shippingbox.fill", accessibilityDescription: "Sandbox Menu")
        image?.isTemplate = true
        button.image = image
        button.imagePosition = .imageLeading
        if store.showsRunningCount && store.inventoryAvailable && store.runningCount > 0 {
            button.title = " \(store.runningCount)"
        } else {
            button.title = ""
        }
        button.toolTip = "Sandbox Menu"
    }

    @objc private func togglePopover(_ sender: AnyObject?) {
        if popover.isShown {
            popover.performClose(sender)
            return
        }
        guard let button = statusItem?.button else { return }
        store.panelOpen = true
        store.refresh()
        activateApp()
        popover.show(relativeTo: button.bounds, of: button, preferredEdge: .minY)
        popover.contentViewController?.view.window?.makeKey()
    }

    private func openSettings() {
        popover.performClose(nil)
        let window: NSWindow
        if let existing = settingsWindow {
            window = existing
        } else {
            let controller = NSHostingController(rootView: SettingsView(store: store))
            controller.sizingOptions = [.preferredContentSize]
            let created = NSWindow(contentViewController: controller)
            created.title = "Sandbox Menu Settings"
            created.styleMask = [.titled, .closable]
            created.isReleasedWhenClosed = false
            created.isOpaque = true
            created.backgroundColor = .windowBackgroundColor
            created.center()
            settingsWindow = created
            window = created
        }
        activateApp()
        window.makeKeyAndOrderFront(nil)
    }

    func popoverDidClose(_ notification: Notification) {
        store.panelOpen = false
        store.confirmation = nil
    }

    @objc private func poll(_ timer: Timer) {
        if store.panelOpen || store.settingsOpen || NSApp.isActive || (store.menuBarIconVisible && store.showsRunningCount) {
            store.refresh()
        }
    }

    @objc private func showIcon(_ notification: Notification) {
        store.menuBarIconVisible = true
        updateStatusItem()
    }

    @objc private func hideIcon(_ notification: Notification) {
        store.menuBarIconVisible = false
        popover.performClose(nil)
        updateStatusItem()
    }

    func applicationShouldOpenUntitledFile(_ sender: NSApplication) -> Bool { false }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        store.menuBarIconVisible = true
        updateStatusItem()
        return false
    }

    func applicationWillTerminate(_ notification: Notification) {
        timer?.invalidate()
        cancellable?.cancel()
        DistributedNotificationCenter.default().removeObserver(self)
    }
}

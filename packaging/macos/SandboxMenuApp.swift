import AppKit
import Observation
import SwiftUI

@main
@MainActor
final class SandboxMenuApp: NSObject, NSApplicationDelegate, NSPopoverDelegate {
    private let store = MenuStore()
    private var statusItem: NSStatusItem?
    private lazy var popover: NSPopover = {
        let controller = NSHostingController(rootView: MenuPanelView(store: store) { [weak self] in
            self?.openSettings()
        })
        controller.sizingOptions = [.preferredContentSize]
        let popover = NSPopover()
        popover.behavior = .transient
        popover.animates = false
        popover.delegate = self
        popover.contentViewController = controller
        return popover
    }()
    private var settingsWindow: NSWindow?
    private var backgroundPollTicks = 0
    private var timer: Timer?

    static func main() {
        let app = NSApplication.shared
        let delegate = SandboxMenuApp()
        app.delegate = delegate
        withExtendedLifetime(delegate) { app.run() }
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
        installMainMenu()
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        statusItem = item
        if let button = item.button {
            let bundledIcon = Bundle.main.url(forResource: "PocketMark", withExtension: "png")
                .flatMap { NSImage(contentsOf: $0) }
            let image = NSImage(contentsOf: store.settings.menuIcon) ?? bundledIcon
            image?.size = NSSize(width: 16, height: 16)
            button.image = image
            button.image?.isTemplate = true
            button.setAccessibilityLabel("Pocket Menu")
            button.toolTip = "Pocket Menu"
            button.target = self
            button.action = #selector(togglePopover(_:))
            button.sendAction(on: [.leftMouseUp, .rightMouseUp])
        }
        observeStatusItem()

        let center = DistributedNotificationCenter.default()
        center.addObserver(self, selector: #selector(showIcon(_:)), name: .init("org.smolvm.sandbox-menu.show"),
                           object: nil, suspensionBehavior: .deliverImmediately)
        center.addObserver(self, selector: #selector(hideIcon(_:)), name: .init("org.smolvm.sandbox-menu.hide"),
                           object: nil, suspensionBehavior: .deliverImmediately)
        let timer = Timer(timeInterval: 10, target: self, selector: #selector(poll(_:)), userInfo: nil, repeats: true)
        RunLoop.main.add(timer, forMode: .common)
        self.timer = timer
        store.refresh()
    }

    // An accessory app still needs responder-chain shortcuts to paste a pair
    // code or edit a name in fields hosted inside its popover and window.
    private func installMainMenu() {
        let menu = NSMenu()
        let application = NSMenu(title: "Pocket Menu")
        let settings = application.addItem(withTitle: "Settings…", action: #selector(openSettings), keyEquivalent: ",")
        settings.target = self
        application.addItem(withTitle: "Quit Pocket Menu", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        menu.addItem(withTitle: application.title, action: nil, keyEquivalent: "").submenu = application

        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        menu.addItem(withTitle: edit.title, action: nil, keyEquivalent: "").submenu = edit
        NSApp.mainMenu = menu
    }

    private func observeStatusItem() {
        guard let item = statusItem else { return }
        let (visible, count) = withObservationTracking {
            let count = store.showsRunningCount && store.inventoryAvailable ? store.runningCount : 0
            return (store.menuBarIconVisible, count)
        } onChange: { [weak self] in
            // Observation fires before the write. Read the committed values and
            // subscribe again on the next turn of the main actor.
            Task { @MainActor [weak self] in self?.observeStatusItem() }
        }
        if !visible && popover.isShown { popover.performClose(nil) }
        if item.isVisible != visible { item.isVisible = visible }
        if let button = item.button {
            if button.image == nil {
                button.title = count > 0 ? "Pocket \(count)" : "Pocket"
                button.imagePosition = .noImage
            } else {
                button.title = count > 0 ? " \(count)" : ""
                button.imagePosition = count > 0 ? .imageLeading : .imageOnly
            }
        }
    }

    @objc private func togglePopover(_ sender: NSStatusBarButton) {
        if popover.isShown {
            popover.performClose(sender)
        } else {
            store.refresh()
            NSApp.activate()
            popover.show(relativeTo: sender.bounds, of: sender, preferredEdge: .minY)
            popover.contentViewController?.view.window?.makeKey()
        }
    }

    @objc private func openSettings() {
        popover.performClose(nil)
        if settingsWindow == nil {
            let controller = NSHostingController(rootView: SettingsView(store: store))
            controller.sizingOptions = [.preferredContentSize]
            let window = NSWindow(contentViewController: controller)
            window.title = "Pocket Menu Settings"
            window.styleMask = [.titled, .closable]
            window.isReleasedWhenClosed = false
            window.backgroundColor = .windowBackgroundColor
            window.isOpaque = true
            window.center()
            settingsWindow = window
        }
        store.refresh()
        NSApp.activate()
        settingsWindow?.makeKeyAndOrderFront(nil)
    }

    func popoverDidClose(_ notification: Notification) {
        store.confirmation = nil
        store.expandedMachineActionsID = nil
    }

    @objc private func poll(_ timer: Timer) {
        if NSApp.isActive || popover.isShown || settingsWindow?.isVisible == true {
            backgroundPollTicks = 0
            store.refresh()
        } else if store.menuBarIconVisible && store.showsRunningCount {
            backgroundPollTicks += 1
            if backgroundPollTicks >= 6 {
                backgroundPollTicks = 0
                store.refresh()
            }
        }
    }

    @objc private func showIcon(_ notification: Notification) { store.menuBarIconVisible = true }
    @objc private func hideIcon(_ notification: Notification) { store.menuBarIconVisible = false }

    func applicationShouldOpenUntitledFile(_ sender: NSApplication) -> Bool { false }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        store.menuBarIconVisible = true
        return false
    }

    func applicationWillTerminate(_ notification: Notification) {
        timer?.invalidate()
        DistributedNotificationCenter.default().removeObserver(self)
    }
}

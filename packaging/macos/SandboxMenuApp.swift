import SwiftUI

@main
struct SandboxMenuApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @StateObject private var store = MenuStore.shared

    var body: some Scene {
        MenuBarExtra(isInserted: $store.menuBarIconVisible) {
            MenuPanelView(store: store)
        } label: {
            HStack(spacing: 3) {
                if let icon = store.brandIcon { Image(nsImage: icon) }
                else { Image(systemName: "shippingbox.fill") }
                if store.showsRunningCount && store.inventoryAvailable && store.runningCount > 0 {
                    Text("\(store.runningCount)").monospacedDigit()
                }
            }
            .accessibilityLabel("Sandbox Menu")
        }
        .menuBarExtraStyle(.window)

        settingsWindow
    }

    private var settingsWindow: some Scene {
        let window = Window("Sandbox Menu Settings", id: "settings") {
            SettingsView(store: store)
        }
        .windowResizability(.contentSize)
        if #available(macOS 15.0, *) {
            return window.defaultLaunchBehavior(.suppressed).restorationBehavior(.disabled)
        }
        return window
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    private let store = MenuStore.shared
    private var timer: Timer?

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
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

    @objc private func poll(_ timer: Timer) {
        if store.panelOpen || store.settingsOpen || NSApp.isActive || (store.menuBarIconVisible && store.showsRunningCount) {
            store.refresh()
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

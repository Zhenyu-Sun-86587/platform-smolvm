import Foundation
#if canImport(ServiceManagement)
import ServiceManagement
#endif

enum LoginItem {
    private enum State {
        case off, enabled, requiresApproval
    }

    private static var state: State {
        #if canImport(ServiceManagement)
        if #available(macOS 13.0, *) {
            switch SMAppService.mainApp.status {
            case .enabled: return .enabled
            case .requiresApproval: return .requiresApproval
            default: return .off
            }
        }
        #endif
        return .off
    }

    static var statusDescription: String {
        switch state {
        case .off: return "Off"
        case .enabled: return "Enabled"
        case .requiresApproval: return "Requires approval in System Settings"
        }
    }

    static var isEnabled: Bool { state != .off }
    static var requiresApproval: Bool { state == .requiresApproval }

    static func setEnabled(_ enabled: Bool) throws {
        #if canImport(ServiceManagement)
        if #available(macOS 13.0, *) {
            if enabled { try SMAppService.mainApp.register() }
            else { try SMAppService.mainApp.unregister() }
            return
        }
        #endif
        throw CLIError(message: "Launch at login requires macOS 13 or later.")
    }

    static func openSystemSettings() {
        #if canImport(ServiceManagement)
        if #available(macOS 13.0, *) { SMAppService.openSystemSettingsLoginItems() }
        #endif
    }
}

import SwiftUI

struct MachineRowView: View {
    let store: MenuStore
    let machine: Machine
    let origin: URL
    let guestRelease: String?
    @State private var hovered = false
    @FocusState private var focused: Bool

    private var controlsVisible: Bool { hovered || focused }
    private var canChange: Bool { store.inventoryAvailable && store.busy == nil && !machine.operationInProgress }
    private var running: Bool { machine.powerState == "running" }
    private var console: URL? { machine.consoleURL(at: origin) }
    private var browserURL: URL? { machine.website ?? console }
    private var canConnect: Bool {
        canChange && machine.canConnect && (running || PowerAction.wake.enabled(for: machine))
    }
    private var statusColor: Color {
        if machine.operationInProgress || store.activeMachineID == machine.machineId { return .blue }
        switch machine.powerState {
        case "running": return .green
        case "standby", "hibernated": return .orange
        default: return .gray
        }
    }

    static let height: CGFloat = 52

    var body: some View {
        HStack(spacing: 9) {
            Circle().fill(statusColor).frame(width: 8, height: 8)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 5) {
                    Text(machine.name).fontWeight(.semibold).lineLimit(1).help(machine.name)
                    if let guestRelease, !guestRelease.isEmpty {
                        Text(guestRelease)
                            .font(.caption2.weight(.medium)).lineLimit(1).truncationMode(.tail)
                            .padding(.horizontal, 5).padding(.vertical, 1)
                            .background(.quaternary, in: Capsule())
                            .help("Guest release · \(guestRelease)")
                    }
                }
                Text([machine.resources?.description, machine.badge].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · "))
                    .font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer(minLength: 0)
            ZStack(alignment: .trailing) {
                Text(store.status(of: machine)).font(.caption.weight(.semibold)).foregroundStyle(statusColor)
                    .padding(.horizontal, 6).padding(.vertical, 2)
                    .background(statusColor.opacity(0.14), in: RoundedRectangle(cornerRadius: 5))
                    .opacity(controlsVisible ? 0 : 1)
                HStack(spacing: 4) {
                    if running {
                        shortcut("terminal", "Connect in \(store.terminalChoice.title)") { store.connect(machine) }
                            .disabled(!canConnect)
                        shortcut("safari", "Open in browser") { store.open(browserURL) }.disabled(browserURL == nil)
                    } else if machine.powerState == "stopped" || ["standby", "hibernated"].contains(machine.powerState) {
                        let action: PowerAction = machine.powerState == "stopped" ? .start : .wake
                        shortcut("play.fill", action.rawValue) { store.power(action, machine: machine) }
                            .disabled(!canChange || !action.enabled(for: machine))
                    }
                }
                .opacity(controlsVisible ? 1 : 0)
            }
            .fixedSize()
            Menu { actions } label: { Image(systemName: "ellipsis").frame(width: 22, height: 24) }
                .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
                .accessibilityLabel("Actions for \(machine.name)").help("Machine actions")
        }
        .padding(.horizontal, 8)
        .frame(height: Self.height)
        .background(Color.primary.opacity(controlsVisible ? 0.06 : 0), in: RoundedRectangle(cornerRadius: 8))
        .contentShape(Rectangle())
        .onHover { hovered = $0 }
        .focusable()
        .focused($focused)
        .contextMenu { actions }
    }

    private func shortcut(_ symbol: String, _ title: String, action: @escaping () -> Void) -> some View {
        Button(action: action) { Image(systemName: symbol).frame(width: 20, height: 22) }
            .buttonStyle(.borderless).accessibilityLabel(title).help(title)
    }

    @ViewBuilder private var actions: some View {
        Button("Connect in \(store.terminalChoice.title)") { store.connect(machine) }.disabled(!canConnect)
        if let website = machine.website { Button("Open website") { store.open(website) } }
        if machine.hasDesktop {
            Button("Open desktop") { store.open(machine.desktopURL(at: origin)) }
                .disabled(!running || machine.desktopURL(at: origin) == nil)
        }
        Button("Open in console") { store.open(console) }.disabled(console == nil)
        Divider()
        Button("Copy URL") { if let browserURL { store.copy(browserURL.absoluteString) } }.disabled(browserURL == nil)
        Button("Copy connect command") { store.copy(machine.connectCommand) }
        Divider()
        Button("Fork machine…") { store.page = .fork(machine) }.disabled(!canChange || !machine.canFork)
        Button("Save snapshot…") { store.page = .snapshot(machine) }.disabled(!canChange || !machine.canSaveSnapshot)
        Divider()
        ForEach(PowerAction.available(for: machine), id: \.self) { action in
            Button(action.rawValue, role: action == .remove ? .destructive : nil) { store.power(action, machine: machine) }
                .disabled(!canChange || !action.enabled(for: machine))
        }
    }
}

import SwiftUI

struct MachineRowView: View {
    private enum FocusTarget: Hashable {
        case details
        case shortcut(String)
        case actions
    }

    let store: MenuStore
    let machine: Machine
    let origin: URL
    @State private var hovered = false
    @FocusState private var focus: FocusTarget?

    private var expanded: Bool { store.expandedMachineActionsID == machine.machineId }
    private var controlsVisible: Bool { expanded || hovered || focus != nil }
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
        VStack(spacing: 0) {
            row
            if expanded {
                VStack(alignment: .leading, spacing: 6) {
                    actions
                }
                .buttonStyle(.borderless)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 16).padding(.vertical, 8)
                .background(.quaternary, in: RoundedRectangle(cornerRadius: 8))
                .padding(.bottom, 4)
            }
        }
    }

    private var row: some View {
        HStack(spacing: 9) {
            Circle().fill(statusColor).frame(width: 8, height: 8)
            VStack(alignment: .leading, spacing: 2) {
                Text(machine.name).fontWeight(.semibold).lineLimit(1).help(machine.name)
                Text([machine.resources?.description, machine.badge].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · "))
                    .font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            .focusable()
            .focused($focus, equals: .details)
            .focusEffectDisabled()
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
            // Keep the action panel in the status-item popover. A nested
            // tracking menu can close when the parent refreshes or takes focus.
            Button {
                store.expandedMachineActionsID = expanded ? nil : machine.machineId
            } label: { Image(systemName: "ellipsis").frame(width: 22, height: 24) }
            .buttonStyle(.borderless).fixedSize()
            .accessibilityLabel("Actions for \(machine.name)")
            .accessibilityValue(expanded ? "Expanded" : "Collapsed").help("Machine actions")
            .focused($focus, equals: .actions)
        }
        .padding(.horizontal, 8)
        .frame(height: Self.height)
        .background(Color.primary.opacity(controlsVisible ? 0.06 : 0), in: RoundedRectangle(cornerRadius: 8))
        .contentShape(Rectangle())
        .onHover { hovered = $0 }
        .contextMenu { actions }
    }

    private func shortcut(_ symbol: String, _ title: String, action: @escaping () -> Void) -> some View {
        Button(action: action) { Image(systemName: symbol).frame(width: 20, height: 22) }
            .buttonStyle(.borderless).accessibilityLabel(title).help(title)
            .focused($focus, equals: .shortcut(symbol))
    }

    private func choose(_ action: () -> Void) {
        store.expandedMachineActionsID = nil
        action()
    }

    @ViewBuilder private var actions: some View {
        Button("Connect in \(store.terminalChoice.title)") { choose { store.connect(machine) } }.disabled(!canConnect)
        if let website = machine.website { Button("Open website") { choose { store.open(website) } } }
        if machine.hasDesktop {
            Button("Open desktop") { choose { store.open(machine.desktopURL(at: origin)) } }
                .disabled(!running || machine.desktopURL(at: origin) == nil)
        }
        Button("Open in console") { choose { store.open(console) } }.disabled(console == nil)
        Divider()
        Button("Copy URL") { choose { if let browserURL { store.copy(browserURL.absoluteString) } } }.disabled(browserURL == nil)
        Button("Copy connect command") { choose { store.copy(machine.connectCommand) } }
        Divider()
        Button("Fork machine…") { choose { store.page = .fork(machine) } }.disabled(!canChange || !machine.canFork)
        Button("Save snapshot…") { choose { store.page = .snapshot(machine) } }.disabled(!canChange || !machine.canSaveSnapshot)
        Divider()
        ForEach(PowerAction.available(for: machine), id: \.self) { action in
            Button(action.rawValue, role: action == .remove ? .destructive : nil) { choose { store.power(action, machine: machine) } }
                .disabled(!canChange || !action.enabled(for: machine))
        }
    }
}

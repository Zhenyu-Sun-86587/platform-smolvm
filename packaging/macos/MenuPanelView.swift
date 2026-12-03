import SwiftUI

struct MenuPanelView: View {
    @ObservedObject var store: MenuStore
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        VStack(spacing: 0) {
            if store.page == .machines {
                header
            } else {
                HStack {
                    Button { store.page = .machines } label: { Label("Back", systemImage: "chevron.left") }
                    Spacer()
                    Text(store.page.title).fontWeight(.semibold).lineLimit(1)
                }
                .buttonStyle(.plain)
                .padding(12)
            }
            Divider()
            InlineCards(store: store)
            switch store.page {
            case .machines: machineList
            case .create: CreateMachineView(store: store)
            case .fork, .snapshot: MachineNameView(store: store, page: store.page).id(store.page.title)
            case .pair: PairView(store: store) { store.page = .machines }
            case .devices: DevicesView(store: store)
            }
            FeedbackStrip(store: store)
            if store.page == .machines {
                Divider()
                footer
            }
        }
        .frame(width: 348)
        .fixedSize(horizontal: false, vertical: true)
        .onAppear { store.panelOpen = true; store.refresh() }
        .onDisappear { store.panelOpen = false }
    }

    private var header: some View {
        HStack(spacing: 8) {
            Menu {
                ForEach(store.profiles, id: \.self) { name in
                    Button {
                        store.selectProfile(name)
                    } label: {
                        if name == store.selectedProfile { Label(name, systemImage: "checkmark") }
                        else { Text(name) }
                    }
                }
                Divider()
                Button("Pair / Sign In…") { store.page = .pair }
                if store.signedIn {
                    Button("Devices…") { store.page = .devices; store.loadDevices() }
                    Button("Sign Out") { store.signOut() }
                } else {
                    Button("Sign In in Browser…") { store.openTerminal(["login", "--browser", "--no-ssh-config"]) }
                }
                Divider()
                Button("Refresh") { store.retryRefresh() }
            } label: {
                HStack(spacing: 5) {
                    Image(systemName: "shippingbox.fill")
                    Text(store.profile?.displayName ?? "Not signed in").fontWeight(.bold).lineLimit(1)
                    Image(systemName: "chevron.down").font(.caption2.weight(.bold))
                }
            }
            .menuStyle(.borderlessButton)
            .menuIndicator(.hidden)
            .fixedSize(horizontal: false, vertical: true)
            .disabled(store.busy != nil)
            Spacer(minLength: 0)
            Text("\(store.runningCount) of \(store.machines.count) running")
                .font(.system(size: 12)).monospacedDigit().foregroundStyle(.secondary).fixedSize()
            if store.refreshing {
                ProgressView().controlSize(.small).frame(width: 20).accessibilityLabel("Refreshing")
            } else {
                Button { store.retryRefresh() } label: { Image(systemName: "arrow.clockwise").frame(width: 20) }
                    .buttonStyle(.plain).accessibilityLabel("Refresh").help("Refresh").disabled(store.busy != nil)
            }
        }
        .padding(.horizontal, 12)
        .frame(height: 40)
    }

    @ViewBuilder private var machineList: some View {
        if !store.signedIn, store.profile != nil {
            PairView(store: store) { store.page = .machines }
        } else if store.machines.isEmpty {
            Text(store.refreshing ? "Loading machines…" : store.inventoryAvailable ? "No machines yet" : "Machines unavailable")
                .foregroundStyle(.secondary).frame(maxWidth: .infinity, alignment: .leading).padding(14)
        } else if let origin = store.profile?.origin {
            ScrollView {
                LazyVStack(spacing: 0) {
                    ForEach(store.machines, id: \.machineId) { machine in
                        MachineRowView(store: store, machine: machine, origin: origin)
                    }
                }
                .padding(.horizontal, 6)
            }
            .frame(height: min(380, CGFloat(store.machines.count) * 46))
            .padding(.vertical, 4)
        }
    }

    private var footer: some View {
        HStack(spacing: 12) {
            Button(action: store.loadTemplates) { Label("New machine", systemImage: "plus") }
                .disabled(!store.signedIn || !store.inventoryAvailable || store.busy != nil)
            Spacer(minLength: 0)
            Button { store.open(store.profile?.origin) } label: { Label("Console", systemImage: "arrow.up.right.square") }
                .disabled(store.profile?.origin == nil)
            Button {
                if #available(macOS 14.0, *) { NSApp.activate() }
                else { NSApp.activate(ignoringOtherApps: true) }
                openWindow(id: "settings")
            } label: { Image(systemName: "gearshape") }
            .accessibilityLabel("Settings").help("Settings")
            Button { NSApp.terminate(nil) } label: { Image(systemName: "power").foregroundStyle(.red) }
                .accessibilityLabel("Quit Sandbox Menu").help("Quit Sandbox Menu")
        }
        .buttonStyle(.plain)
        .padding(.horizontal, 12)
        .frame(height: 36)
    }
}

struct InlineCards: View {
    @ObservedObject var store: MenuStore

    var body: some View {
        if let error = store.inlineError {
            card(title: error.title, symbol: "exclamationmark.triangle.fill", message: error.message, isError: true) {
                if let retry = error.openInTerminal { Button("Open in Terminal", action: retry) }
                Button("Dismiss") { store.inlineError = nil }
            }
        }
        if let prompt = store.confirmation {
            card(title: prompt.title, symbol: prompt.symbol, message: prompt.message, isError: false) {
                Button("Cancel") { store.confirmation = nil }
                Button {
                    store.confirmation = nil
                    prompt.perform()
                } label: { Text(prompt.button).bold().foregroundStyle(.white) }
                .buttonStyle(.borderedProminent).tint(.red)
            }
        }
    }

    private func card<Buttons: View>(title: String, symbol: String, message: String, isError: Bool,
                                     @ViewBuilder buttons: () -> Buttons) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Image(systemName: symbol).foregroundStyle(.red)
                Text(title).bold()
            }
            ViewThatFits(in: .vertical) {
                Text(message).textSelection(.enabled).fixedSize(horizontal: false, vertical: true)
                ScrollView { Text(message).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading) }
                    .frame(height: 100)
            }
            .frame(maxHeight: 100, alignment: .topLeading)
            .fixedSize(horizontal: false, vertical: true)
            HStack { Spacer(); buttons() }.buttonStyle(.bordered)
        }
        .padding(12)
        .background(Color.red.opacity(isError ? 0.10 : 0.09), in: RoundedRectangle(cornerRadius: 10))
        .overlay(RoundedRectangle(cornerRadius: 10).strokeBorder(Color.red.opacity(isError ? 0.28 : 0.32)))
        .padding(8)
    }
}

struct FeedbackStrip: View {
    @ObservedObject var store: MenuStore

    var body: some View {
        if let message = store.busy ?? store.feedback {
            HStack(spacing: 7) {
                if store.busy != nil { ProgressView().controlSize(.small) }
                Text(message).font(.callout).lineLimit(2)
                Spacer()
            }
            .padding(.horizontal, 12).padding(.vertical, 6)
        }
    }
}

private struct MachineRowView: View {
    @ObservedObject var store: MenuStore
    let machine: Machine
    let origin: URL
    @State private var hovered = false
    @State private var trackingMenu: ObjectIdentifier?
    @FocusState private var focused: Bool

    private var controlsVisible: Bool { hovered || focused || trackingMenu != nil }
    private var canChange: Bool { store.inventoryAvailable && store.busy == nil && !machine.operationInProgress }
    private var running: Bool { machine.powerState == "running" }
    private var console: URL? { machine.consoleURL(at: origin) }
    private var browserURL: URL? { machine.website ?? console }
    private var canConnect: Bool {
        canChange && machine.canConnect && (running || PowerAction.wake.enabled(for: machine))
    }
    private var statusColor: Color {
        if machine.operationInProgress { return .blue }
        switch machine.powerState {
        case "running": return .green
        case "standby", "hibernated": return .orange
        default: return .gray
        }
    }

    var body: some View {
        HStack(spacing: 9) {
            Circle().fill(statusColor).frame(width: 8, height: 8)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 5) {
                    Text(machine.name).fontWeight(.semibold).lineLimit(1).help(machine.name)
                    Text(machine.badge)
                        .font(.system(size: 9, weight: .semibold)).foregroundStyle(.secondary)
                        .padding(.horizontal, 4).padding(.vertical, 1)
                        .overlay(RoundedRectangle(cornerRadius: 3).strokeBorder(.secondary.opacity(0.35)))
                        .fixedSize()
                }
                if let resources = machine.resources, !resources.description.isEmpty {
                    Text(resources.description).font(.system(size: 12)).foregroundStyle(.secondary)
                }
            }
            Spacer(minLength: 0)
            ZStack(alignment: .trailing) {
                Text(machine.status).font(.caption.weight(.semibold)).foregroundStyle(statusColor)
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
                    Menu { actions } label: { Image(systemName: "ellipsis").frame(width: 20, height: 22) }
                        .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
                        .accessibilityLabel("Actions for \(machine.name)").help("Machine actions")
                }
                // Keep the Menu mounted while AppKit tracks its popup outside the row.
                .focused($focused)
                .opacity(controlsVisible ? 1 : 0)
            }
            .fixedSize()
        }
        .padding(.horizontal, 8)
        .frame(height: 46)
        .background(Color.primary.opacity(controlsVisible ? 0.06 : 0), in: RoundedRectangle(cornerRadius: 8))
        .contentShape(Rectangle())
        .onHover { hovered = $0 }
        .onReceive(NotificationCenter.default.publisher(for: NSMenu.didBeginTrackingNotification)) { note in
            if hovered, trackingMenu == nil, let menu = note.object as? NSMenu { trackingMenu = ObjectIdentifier(menu) }
        }
        .onReceive(NotificationCenter.default.publisher(for: NSMenu.didEndTrackingNotification)) { note in
            if let menu = note.object as? NSMenu, trackingMenu == ObjectIdentifier(menu) { trackingMenu = nil }
        }
        .contextMenu { actions }
    }

    private func shortcut(_ symbol: String, _ title: String, action: @escaping () -> Void) -> some View {
        Button(action: action) { Image(systemName: symbol).frame(width: 20, height: 22) }
            .buttonStyle(.plain).accessibilityLabel(title).help(title)
    }

    @ViewBuilder private var actions: some View {
        Button("Connect in \(store.terminalChoice.title)") { store.connect(machine) }.disabled(!canConnect)
        if let website = machine.website { Button("Open \(website.absoluteString)") { store.open(website) } }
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

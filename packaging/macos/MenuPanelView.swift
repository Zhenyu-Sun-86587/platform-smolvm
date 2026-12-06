import SwiftUI

struct MenuPanelView: View {
    let store: MenuStore
    let onOpenSettings: () -> Void

    var body: some View {
        VStack(spacing: 0) {
            if store.page == .machines {
                header
            } else {
                HStack(spacing: 10) {
                    Button { store.page = .machines } label: { Label("Back", systemImage: "chevron.left") }
                        .buttonStyle(.borderless)
                    Text(store.page.title).font(.headline).lineLimit(1)
                    Spacer()
                }
                .padding(.horizontal, 14).frame(height: 44)
            }
            Divider()
            InlineCards(store: store)
            switch store.page {
            case .machines:
                if store.profile != nil && !store.signedIn {
                    PairView(store: store) { store.page = .machines }
                } else {
                    MachineListView(store: store).id(store.selectedProfile)
                }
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
        .frame(width: 392)
        .fixedSize(horizontal: false, vertical: true)
    }

    private var header: some View {
        HStack(spacing: 8) {
            Menu {
                Section("Profiles") {
                    ForEach(store.profiles, id: \.self) { name in
                        Button { store.selectProfile(name) } label: {
                            if name == store.selectedProfile { Label(name, systemImage: "checkmark") }
                            else { Text(name) }
                        }
                    }
                }
                if !store.organizations.isEmpty {
                    Section("Organizations") {
                        ForEach(store.organizations, id: \.organizationId) { organization in
                            Button { store.selectOrganization(organization.organizationId) } label: {
                                if organization.organizationId == store.activeOrganization {
                                    Label(organization.name, systemImage: "checkmark")
                                } else { Text(organization.name) }
                            }
                        }
                    }
                }
                Button("Pair / Sign In…") { store.page = .pair }
                if store.signedIn {
                    Button("Devices…") {
                        store.page = .devices
                        store.loadDevices()
                    }
                    Button("Sign Out") { store.signOut() }
                } else {
                    Button("Sign In in Browser…") { store.browserLogin() }
                }
                Divider()
                Button("Refresh", action: store.retryRefresh)
            } label: {
                Label(store.organizations.first(where: { $0.organizationId == store.activeOrganization })?.name ?? store.profile?.displayName ?? store.selectedProfile, systemImage: "person.crop.circle")
                    .font(.headline).lineLimit(1)
            }
            .menuStyle(.borderlessButton)
            .disabled(store.busy != nil)
            Spacer(minLength: 0)
            if store.inventoryAvailable {
                Text("\(store.runningCount) of \(store.machines.count) running")
                    .font(.caption.weight(.medium)).monospacedDigit().fixedSize()
                    .padding(.horizontal, 7).padding(.vertical, 3)
                    .background(.quaternary, in: Capsule())
            }
            if store.refreshing {
                ProgressView().controlSize(.small).frame(width: 22).accessibilityLabel("Refreshing")
            } else {
                Button(action: store.retryRefresh) { Label("Refresh", systemImage: "arrow.clockwise") }
                    .labelStyle(.iconOnly).buttonStyle(.borderless).frame(width: 22)
                    .help("Refresh").disabled(store.busy != nil)
            }
        }
        .padding(.horizontal, 14).frame(height: 44)
    }

    private var footer: some View {
        HStack(spacing: 12) {
            Button(action: store.loadTemplates) { Label("New machine", systemImage: "plus") }
                .buttonStyle(.glass)
                .disabled(!store.signedIn || !store.inventoryAvailable || store.busy != nil)
            Spacer()
            Button { store.open(store.profile?.origin) } label: { Label("Console", systemImage: "arrow.up.right.square") }
                .disabled(store.profile?.origin == nil)
            Button(action: onOpenSettings) { Label("Settings", systemImage: "gearshape") }
                .labelStyle(.iconOnly).help("Settings")
            Button { NSApp.terminate(nil) } label: { Label("Quit Pocket Menu", systemImage: "power") }
                .labelStyle(.iconOnly).help("Quit Pocket Menu")
        }
        .buttonStyle(.borderless).controlSize(.small)
        .padding(.horizontal, 14).padding(.vertical, 9)
    }
}

private struct MachineListView: View {
    let store: MenuStore
    @State private var filter = ""
    @FocusState private var editingFilter: Bool

    private var showsFilter: Bool { store.machines.count >= 5 }

    var body: some View {
        let query = filter.trimmingCharacters(in: .whitespacesAndNewlines)
        let matches = !showsFilter || query.isEmpty ? store.machines : store.machines.filter {
            $0.name.localizedCaseInsensitiveContains(query) || store.status(of: $0).localizedCaseInsensitiveContains(query)
                || $0.powerState.localizedCaseInsensitiveContains(query)
        }
        VStack(spacing: 4) {
            if showsFilter {
                HStack(spacing: 6) {
                    Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
                    TextField("Filter by name or status", text: $filter)
                        .textFieldStyle(.plain).focused($editingFilter)
                    if !filter.isEmpty {
                        Button {
                            filter = ""
                            editingFilter = true
                        } label: { Label("Clear filter", systemImage: "xmark.circle.fill") }
                            .labelStyle(.iconOnly).buttonStyle(.borderless)
                    }
                }
                .padding(.horizontal, 8).padding(.vertical, 5)
                .background(.quaternary, in: RoundedRectangle(cornerRadius: 7))
                .padding(.horizontal, 8).padding(.top, 4)
            }
            if store.machines.isEmpty {
                let title = store.refreshing ? "Loading machines…" : store.inventoryAvailable ? "No machines yet" : "Machines unavailable"
                Text(title).foregroundStyle(.secondary).padding(16)
            } else if matches.isEmpty {
                Text("No matching machines").foregroundStyle(.secondary).padding(16)
            } else if let origin = store.profile?.origin {
                let expandedID = store.expandedMachineActionsID
                let hasExpanded = matches.contains { $0.machineId == expandedID }
                ScrollViewReader { scroll in
                    ScrollView {
                        LazyVStack(spacing: 0) {
                            ForEach(matches, id: \.machineId) { machine in
                                MachineRowView(store: store, machine: machine, origin: origin)
                            }
                        }.padding(.horizontal, 6)
                    }
                    .frame(height: hasExpanded ? 364 : min(364, CGFloat(matches.count) * MachineRowView.height))
                    .onChange(of: expandedID) { _, id in
                        if let id, hasExpanded { scroll.scrollTo(id, anchor: .top) }
                    }
                }
            }
        }
        .padding(.vertical, 4)
        .onChange(of: showsFilter) { _, visible in if !visible { filter = "" } }
    }
}

import SwiftUI

struct CreateMachineView: View {
    private enum Source: Hashable { case template, snapshot }

    let store: MenuStore
    @State private var name = ""
    @State private var suggestion: String
    @State private var template: Template?
    @State private var size = MachineSize.standard
    @State private var source = Source.template
    @State private var snapshotID: String?
    @State private var connectAfter = false

    init(store: MenuStore) {
        self.store = store
        _suggestion = State(initialValue: suggestedMachineName(excluding: Set(store.machines.map(\.name))))
    }

    private var snapshot: MachineSnapshot? { store.snapshots.first { $0.snapshotId == snapshotID } }

    private var createSource: MachineCreateSource? {
        switch source {
        case .template: return store.templates.isEmpty ? nil : .template(template, size)
        case .snapshot: return snapshot.map(MachineCreateSource.snapshot)
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 10) {
                GridRow {
                    Text("Name")
                    TextField("Name", text: $name, prompt: Text(suggestion))
                        .labelsHidden()
                }
                GridRow {
                    Text("Source")
                    Picker("Source", selection: $source) {
                        Text("Template").tag(Source.template)
                        Text("Snapshot").tag(Source.snapshot)
                    }.pickerStyle(.segmented).labelsHidden()
                }
                if source == .template {
                    GridRow {
                        Text("Template")
                        if store.templates.isEmpty {
                            Text(store.busy == nil ? "No templates available" : "Loading…").foregroundStyle(.secondary)
                        } else {
                            Picker("Template", selection: $template) {
                                Text("Automatic").tag(nil as Template?)
                                ForEach(store.templates, id: \.templateId) { Text($0.title).tag(Optional($0)) }
                            }.labelsHidden()
                        }
                    }
                    GridRow {
                        Text("Size")
                        Picker("Size", selection: $size) {
                            ForEach(MachineSize.presets, id: \.self) { Text($0.title).tag($0) }
                        }.labelsHidden()
                    }
                } else {
                    GridRow {
                        Text("Snapshot")
                        if store.snapshots.isEmpty {
                            Text(store.busy == nil ? "No snapshots available" : "Loading…").foregroundStyle(.secondary)
                        } else {
                            let titles = MachineSnapshot.menuTitles(for: store.snapshots)
                            Picker("Snapshot", selection: $snapshotID) {
                                Text("Choose a snapshot").tag(nil as String?)
                                ForEach(store.snapshots, id: \.snapshotId) { item in
                                    Text(titles[item.snapshotId, default: "Snapshot"]).tag(Optional(item.snapshotId))
                                }
                            }.labelsHidden()
                        }
                    }
                    if let snapshot {
                        if let version = snapshot.displayVersion {
                            GridRow {
                                Text("Version")
                                Text(version)
                            }
                        }
                        GridRow {
                            Text("Size")
                            Text(snapshot.size ?? "Saved snapshot size")
                        }
                    }
                }
            }
            Toggle("Connect in \(store.terminalChoice.title) after creation", isOn: $connectAfter)
                .toggleStyle(.checkbox)
            HStack {
                Spacer()
                Button("Create machine") {
                    guard let createSource else { return }
                    let entry = name.trimmingCharacters(in: .whitespacesAndNewlines)
                    store.create(name: entry.isEmpty ? suggestion : entry, source: createSource, connectAfter: connectAfter)
                }
                .buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
                .disabled(createSource == nil || !store.inventoryAvailable)
            }
        }
        .padding(14).disabled(store.busy != nil)
        .onChange(of: source) { _, newValue in
            if newValue == .snapshot { store.loadSnapshots() }
        }
    }
}

struct MachineNameView: View {
    let store: MenuStore
    let page: MenuPage
    @State private var name: String
    private let fieldTitle: String
    private let button: String
    private let note: String?

    init(store: MenuStore, page: MenuPage) {
        self.store = store
        self.page = page
        if case .fork(let machine) = page {
            let base = "\(machine.name)-fork"
            let existing = Set(store.machines.map(\.name))
            _name = State(initialValue: base.utf8.count <= 255 && !existing.contains(base)
                          ? base : suggestedMachineName(excluding: existing))
            fieldTitle = "New name"
            button = "Fork machine"
            note = machine.usesKernelCoW ? "Creates an instant copy with kernel CoW." : "Creates an independent copy of this machine."
        } else {
            let formatter = DateFormatter()
            formatter.locale = Locale(identifier: "en_US_POSIX")
            formatter.dateFormat = "'snap-'yyyyMMdd-HHmmss"
            _name = State(initialValue: formatter.string(from: Date()))
            fieldTitle = "Snapshot name"
            button = "Save snapshot"
            note = nil
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(fieldTitle).font(.callout.weight(.semibold))
            TextField(fieldTitle, text: $name)
            if let note { Text(note).font(.callout).foregroundStyle(.secondary) }
            HStack {
                Spacer()
                Button(button) { store.save(page, name: name) }
                    .buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
                    .disabled(name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !store.inventoryAvailable)
            }
        }
        .padding(12).disabled(store.busy != nil)
    }
}

struct PairView: View {
    let store: MenuStore
    let done: @MainActor () -> Void
    @State private var entry = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Pair Code or server URL").font(.callout.weight(.semibold))
            TextField("dfp1_… or https://your-server", text: $entry)
            HStack {
                Button("Open Console") {
                    store.open(ConnectionInput.serverURL(entry) ?? store.profile?.origin ?? URL(string: "https://127.0.0.1:8443"))
                }.buttonStyle(.link)
                Spacer()
                let empty = entry.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                let browser = empty || ConnectionInput.serverURL(entry) != nil
                Button(browser ? "Sign In in Browser…" : "Pair") {
                    if empty { store.browserLogin(onSuccess: done) }
                    else { store.pair(entry) { entry = ""; done() } }
                }
                .buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
            }
        }
        .padding(12).disabled(store.busy != nil)
    }
}

struct DevicesView: View {
    let store: MenuStore

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 8) {
                HStack {
                    Text("Paired devices").font(.headline)
                    Spacer()
                    Button(action: store.loadDevices) { Label("Refresh devices", systemImage: "arrow.clockwise") }
                        .labelStyle(.iconOnly).buttonStyle(.borderless).disabled(!store.signedIn)
                }
                ForEach(store.devices.devices ?? [], id: \.deviceId) { device in
                    HStack {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(device.label.isEmpty ? device.deviceId : device.label)
                                .fontWeight(.semibold).help(device.deviceId)
                            let state = device.enabled ? (device.connected ? "Connected" : "Offline") : "Disabled"
                            Text([state, device.platform, device.deviceId == store.profile?.deviceId ? "This Mac" : nil,
                                  device.deviceId == store.devices.defaultDeviceId ? "Default" : nil,
                                  device.connected ? nil : device.lastSeenAt.map { "Seen " + $0 }]
                                .compactMap { $0 }.joined(separator: " · "))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Button("Revoke", role: .destructive) { store.revoke(device) }.disabled(!device.enabled)
                    }
                }
                if store.devices.devices?.isEmpty != false && store.busy == nil {
                    Text("No devices registered.").foregroundStyle(.secondary)
                }
                Divider()
                Text("This Mac").font(.headline)
                let daemon = store.daemonStatus
                Toggle("Synchronize SSH aliases", isOn: Binding(get: { daemon?.sshSyncEnabled == true },
                        set: { store.changeDaemon(["settings", "--ssh-sync=\($0)"]) })).disabled(daemon == nil)
                Button("Install SSH Include", action: store.installSSHInclude).disabled(!store.signedIn)
                if let date = daemon?.lastSshSyncAt {
                    Text("Last SSH sync \(date) · \(daemon?.sshAliasCount ?? 0) aliases").font(.caption)
                }
                Toggle("Enable local bridge", isOn: Binding(get: { daemon?.bridgeEnabled == true },
                        set: { store.changeDaemon(["settings", "--bridge=\($0)"]) })).disabled(daemon == nil)
                Toggle("Share Dedicated Chrome", isOn: Binding(get: { daemon?.browserEnabled == true },
                        set: { store.changeDaemon(["settings", "--browser=\($0)"]) }))
                    .disabled(daemon?.bridgeEnabled != true)
                Button("Share Clipboard Image", action: store.shareClipboard)
                    .disabled(daemon?.running != true || daemon?.bridgeEnabled != true)
                if let daemon, daemon.running && daemon.bridgeEnabled {
                    Text(daemon.bridgeConnected ? "Local bridge connected" : "Local bridge waiting for connection")
                        .font(.caption)
                }
                let problems = [daemon?.platformError, daemon?.sshSyncError, daemon?.bridgeError].compactMap { $0 }
                ForEach(problems.indices, id: \.self) { index in
                    Text(problems[index])
                        .font(.caption).foregroundStyle(.red).textSelection(.enabled)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading).padding(12)
        }
        .frame(height: 280)
        .disabled(store.busy != nil)
    }
}

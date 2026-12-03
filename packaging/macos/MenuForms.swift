import SwiftUI

struct CreateMachineView: View {
    @ObservedObject var store: MenuStore
    @State private var name = ""
    @State private var templateID = ""
    @State private var size = MachineSize.standard

    private var template: Template? {
        store.templates.first { $0.templateId == templateID } ?? store.templates.first
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            TextField("Name (optional)", text: $name)
            if let template {
                Picker("Template", selection: Binding(get: { template.templateId }, set: { templateID = $0 })) {
                    ForEach(store.templates, id: \.templateId) { Text($0.title).tag($0.templateId) }
                }
            } else if store.busy == nil {
                Text("No templates available. Register a template to create a machine.").foregroundStyle(.secondary)
            }
            Text("Size").font(.callout.weight(.semibold))
            LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 6) {
                ForEach(MachineSize.presets.indices, id: \.self) { index in
                    let preset = MachineSize.presets[index]
                    let memory = preset.memoryMib == 512 ? "0.5" : String(preset.memoryMib / 1024)
                    Button { size = preset } label: {
                        Text("\(preset.cpu)c · \(memory)G").monospacedDigit()
                            .frame(maxWidth: .infinity, minHeight: 24).contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .background(Color.accentColor.opacity(preset == size ? 0.14 : 0), in: RoundedRectangle(cornerRadius: 6))
                    .overlay(RoundedRectangle(cornerRadius: 6).strokeBorder(preset == size ? Color.accentColor : .secondary.opacity(0.3)))
                    .accessibilityLabel(preset.title).accessibilityAddTraits(preset == size ? .isSelected : [])
                }
            }
            HStack {
                Spacer()
                Button("Create machine") {
                    if let template { store.create(name: name, template: template, size: size) }
                }
                .buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
                .disabled(template == nil || !store.inventoryAvailable)
            }
        }
        .padding(12).disabled(store.busy != nil)
    }
}

struct MachineNameView: View {
    @ObservedObject var store: MenuStore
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
    @ObservedObject var store: MenuStore
    let done: () -> Void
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
                Button("Pair") { store.pair(entry) { entry = ""; done() } }
                    .buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
                    .disabled(entry.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(12).disabled(store.busy != nil)
    }
}

struct DevicesView: View {
    @ObservedObject var store: MenuStore

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 8) {
                ForEach(store.devices.devices ?? [], id: \.deviceId) { device in
                    HStack {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(device.label.isEmpty ? device.deviceId : device.label)
                                .fontWeight(.semibold).help(device.deviceId)
                            let state = !device.enabled ? "Disabled" : device.connected ? "Connected" : "Offline"
                            Text([state, device.platform, device.deviceId == store.profile?.deviceId ? "This Mac" : nil,
                                  device.deviceId == store.devices.defaultDeviceId ? "Default" : nil,
                                  device.connected ? nil : device.lastSeenAt.map { "Seen " + $0 }]
                                .compactMap { $0 }.joined(separator: " · "))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Button("Revoke") { store.revoke(device) }
                    }
                }
                if store.devices.devices?.isEmpty != false && store.busy == nil {
                    Text("No devices registered.").foregroundStyle(.secondary)
                }
                Divider()
                let daemon = store.daemonStatus
                Toggle("Synchronize SSH aliases", isOn: Binding(get: { daemon?.sshSyncEnabled == true },
                        set: { store.changeDaemon(["settings", "--ssh-sync=\($0)"]) })).disabled(daemon == nil)
                Button("Install SSH Include", action: store.installSSHInclude).disabled(!store.signedIn)
                if let date = daemon?.lastSshSyncAt {
                    Text("Last SSH sync \(date) · \(daemon?.sshAliasCount ?? 0) aliases").font(.caption)
                }
                Toggle("Enable local bridge", isOn: Binding(get: { daemon?.bridgeEnabled == true },
                        set: { store.changeDaemon(["settings", "--bridge=\($0)"]) })).disabled(daemon == nil)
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
        .frame(height: 250)
        .disabled(store.busy != nil)
    }
}

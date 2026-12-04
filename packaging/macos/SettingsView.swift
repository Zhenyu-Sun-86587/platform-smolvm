import SwiftUI

struct SettingsView: View {
    private enum Sheet: String, Identifiable {
        case pair = "Pair / Sign In", devices = "Devices"
        var id: Self { self }
    }

    @Bindable var store: MenuStore
    @State private var sheet: Sheet?
    @State private var executable = ""
    @State private var arguments = ""

    var body: some View {
        VStack(spacing: 0) {
            if sheet == nil {
                InlineCards(store: store)
                FeedbackStrip(store: store)
            }
            Form {
                connectSection
                accountSection
                menuBarSection
                Section("About") {
                    LabeledContent("CLI") {
                        Text(store.settings.executable.path)
                            .lineLimit(1).truncationMode(.middle).help(store.settings.executable.path)
                            .textSelection(.enabled)
                    }
                    LabeledContent("Version", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "Unknown")
                }
            }
            .formStyle(.grouped)
        }
        .frame(width: 480, height: 560)
        .onAppear {
            executable = store.customTerminal.executable
            arguments = store.customTerminal.arguments.joined(separator: "\n")
        }
        .sheet(item: $sheet, onDismiss: { store.confirmation = nil }) { item in
            VStack(spacing: 0) {
                HStack {
                    Text(item.rawValue).font(.headline)
                    Spacer()
                    Button("Done") { sheet = nil }.keyboardShortcut(.cancelAction)
                }.padding(14)
                Divider()
                InlineCards(store: store)
                switch item {
                case .pair: PairView(store: store) { sheet = nil }
                case .devices: DevicesView(store: store)
                }
                FeedbackStrip(store: store)
            }
            .frame(width: 392)
        }
    }

    private var connectSection: some View {
        Section("Connect") {
            Picker("Open shells in", selection: $store.terminalChoice) {
                ForEach(TerminalChoice.allCases, id: \.self) { Text($0.title).tag($0) }
            }
            if store.terminalChoice == .custom {
                TextField("Executable", text: $executable, prompt: Text("/path/to/launcher"))
                VStack(alignment: .leading, spacing: 6) {
                    Text("Arguments").font(.callout.weight(.semibold))
                    TextEditor(text: $arguments)
                        .font(.system(.body, design: .monospaced)).frame(height: 54)
                        .accessibilityLabel("Launcher arguments")
                    Text("One argument per line. Include {script} on its own line.").font(.caption).foregroundStyle(.secondary)
                }
                Button("Save Terminal") { store.saveCustomTerminal(executable, arguments: arguments) }
            }
        }
    }

    private var accountSection: some View {
        Section("Account") {
            LabeledContent("Signed in as", value: store.signedIn ? store.profile?.accountName ?? store.selectedProfile : "Not signed in")
            LabeledContent("Server") {
                Text(store.profile?.origin?.absoluteString ?? "—").lineLimit(1).truncationMode(.middle)
                    .textSelection(.enabled)
                if store.profile?.certPinned == true {
                    Label("Pinned", systemImage: "lock.fill").font(.caption)
                        .padding(.horizontal, 6).padding(.vertical, 2).background(.quaternary, in: Capsule())
                }
            }
            HStack {
                Button("Pair / Sign In…") { sheet = .pair }
                if store.signedIn { Button("Sign Out") { store.signOut() } }
            }.disabled(store.busy != nil)
        }
    }

    private var menuBarSection: some View {
        Section("Menu bar") {
            Toggle("Show running count", isOn: $store.showsRunningCount)
            Toggle("Launch at login", isOn: Binding(get: { store.loginEnabled }, set: { store.setLoginEnabled($0) }))
            if store.loginApproval { Button("Open Login Items & Extensions…", action: LoginItem.openSystemSettings) }
            LabeledContent("Background sync") {
                let running = store.daemonStatus?.running == true
                Text(store.daemonStatus == nil ? "Unknown" : running ? "On" : "Off").foregroundStyle(.secondary)
                    .help(store.daemonStatus?.description ?? "")
                Button(running ? "Stop" : "Start") { store.changeDaemon([running ? "stop" : "start"]) }
                    .disabled(store.daemonStatus == nil || (!running && !store.signedIn))
                Button("Devices…") {
                    sheet = .devices
                    store.loadDevices()
                }
            }.disabled(store.busy != nil)
            HStack {
                Button(store.menuBarIconVisible ? "Hide from Menu Bar" : "Show in Menu Bar") { store.menuBarIconVisible.toggle() }
                Spacer()
                Button("Quit Sandbox Menu") { NSApp.terminate(nil) }
            }
        }
    }
}

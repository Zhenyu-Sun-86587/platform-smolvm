import SwiftUI

struct SettingsView: View {
    private enum Sheet: String, Identifiable {
        case pair = "Pair / Sign In", devices = "Devices"
        var id: Self { self }
    }

    @ObservedObject var store: MenuStore
    @State private var sheet: Sheet?
    @State private var executable = ""
    @State private var arguments = ""

    var body: some View {
        VStack(spacing: 0) {
            if sheet == nil { InlineCards(store: store); FeedbackStrip(store: store) }
            Form {
                Section("Connect") {
                    Picker("Open shells in", selection: $store.terminalChoice) {
                        ForEach(TerminalChoice.allCases, id: \.self) { Text($0.title).tag($0) }
                    }
                    if store.terminalChoice == .custom {
                        TextField("Executable", text: $executable, prompt: Text("/path/to/launcher"))
                        VStack(alignment: .leading) {
                            Text("Arguments").font(.callout.weight(.semibold))
                            TextEditor(text: $arguments).font(.system(.body, design: .monospaced)).frame(height: 54)
                                .accessibilityLabel("Launcher arguments")
                            Text("One argument per line. Include {script} on its own line.").font(.caption)
                            Button("Save Terminal") { store.saveCustomTerminal(executable, arguments: arguments) }
                        }
                    }
                }
                Section {
                    LabeledContent("Signed in as", value: store.signedIn ? store.profile?.accountName ?? store.selectedProfile : "Not signed in")
                    LabeledContent("Server") {
                        Text(store.profile?.origin?.host ?? "—").help(store.profile?.origin?.absoluteString ?? "")
                        if store.profile?.certPinned == true {
                            Text("Pinned").font(.caption).padding(.horizontal, 5).padding(.vertical, 1)
                                .background(.secondary.opacity(0.12), in: Capsule())
                        }
                    }
                    HStack {
                        if store.signedIn { Button("Sign Out") { store.signOut() } }
                        Button("Pair / Sign In…") { sheet = .pair }
                    }.disabled(store.busy != nil)
                } header: { Text("Account") } footer: {
                    Text("Signing in or out here updates sandboxctl too.")
                }
                Section("Menu bar") {
                    Toggle("Show how many machines are running", isOn: $store.showsRunningCount)
                    Toggle("Launch at login", isOn: Binding(get: { store.loginEnabled }, set: { store.setLoginEnabled($0) }))
                    if store.loginApproval { Button("Open Login Items & Extensions…", action: LoginItem.openSystemSettings) }
                    LabeledContent("Background sync") {
                        let running = store.daemonStatus?.running == true
                        Text(store.daemonStatus == nil ? "Unknown" : running ? "On" : "Off").foregroundStyle(.secondary)
                            .help(store.daemonStatus?.description ?? "")
                        Button(running ? "Stop" : "Start") { store.changeDaemon([running ? "stop" : "start"]) }
                            .disabled(store.daemonStatus == nil || (!running && !store.signedIn))
                        Button("Devices…") { sheet = .devices; store.loadDevices() }
                    }.disabled(store.busy != nil)
                    HStack {
                        Button(store.menuBarIconVisible ? "Hide from Menu Bar" : "Show in Menu Bar") { store.menuBarIconVisible.toggle() }
                        Spacer()
                        Button("Quit Sandbox Menu") { NSApp.terminate(nil) }
                    }
                }
                Section("About") {
                    LabeledContent("CLI") {
                        Text(store.settings.executable.path).lineLimit(1).truncationMode(.middle).help(store.settings.executable.path)
                    }
                    LabeledContent("Version", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "Unknown")
                }
            }
            .formStyle(.grouped)
        }
        .frame(width: 440, height: 540)
        .background(Color(nsColor: .windowBackgroundColor.withAlphaComponent(1)).ignoresSafeArea())
        .onAppear {
            store.settingsOpen = true
            executable = store.customTerminal.executable
            arguments = store.customTerminal.arguments.joined(separator: "\n")
            store.refresh()
        }
        .onDisappear { store.settingsOpen = false }
        .sheet(item: $sheet, onDismiss: { store.confirmation = nil }) { item in
            VStack(spacing: 0) {
                HStack {
                    Text(item.rawValue).font(.headline)
                    Spacer()
                    Button("Done") { sheet = nil }.keyboardShortcut(.cancelAction)
                }.padding(12)
                Divider()
                InlineCards(store: store)
                switch item {
                case .pair: PairView(store: store) { sheet = nil }
                case .devices: DevicesView(store: store)
                }
                FeedbackStrip(store: store)
            }
            .frame(width: 348)
        }
    }
}

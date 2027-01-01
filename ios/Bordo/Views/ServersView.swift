import SwiftUI
import UniformTypeIdentifiers

struct ServersView: View {
    @EnvironmentObject var profiles: ProfileStore
    @EnvironmentObject var connection: ConnectionManager
    @State private var editing: ServerProfile?
    @State private var deleting: ServerProfile?
    @State private var destroying: ServerProfile?
    @State private var creating = false
    @State private var settingUp = false
    @AppStorage("bordo.lastProfile") private var lastProfile = ""
    @State private var triedAutoConnect = false

    var body: some View {
        NavigationStack {
            List {
                // The error belongs to a server that is still in the list; once it is removed the message goes too.
                if case .failed(let msg) = connection.state, connection.profile.map({ c in profiles.profiles.contains { $0.id == c.id } }) ?? true {
                    ErrorBanner(message: msg).plainRow()
                }
                Group {
                    ForEach(profiles.profiles) { p in
                        Button { start(p) } label: {
                            HStack(spacing: 12) {
                                Avatar(name: p.displayName)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(p.displayName).font(.headline).foregroundStyle(.primary)
                                    Text(p.transport == .https ? (p.baseURL?.host ?? p.url) : "\(p.username)@\(p.host):\(p.sshPort)").font(.footnote).foregroundStyle(.secondary)
                                }
                                Spacer()
                                if case .connecting(let step) = connection.state, connection.profile?.id == p.id {
                                    ProgressView()
                                    Text(step).font(.footnote).foregroundStyle(.secondary).lineLimit(1)
                                } else {
                                    Image(systemName: "chevron.right").font(.footnote).foregroundStyle(.tertiary)
                                }
                            }
                        }
                        .buttonStyle(.plain)
                        .cardRow()
                        .swipeActions(edge: .trailing) {
                            Button(role: .destructive) { deleting = p } label: { Label("Delete", systemImage: "trash") }
                            Button { editing = p } label: { Label("Edit", systemImage: "pencil") }.tint(Theme.info)
                            if p.createdBySetup {
                                Button(role: .destructive) { destroying = p } label: { Label("Delete server", systemImage: "xmark.bin") }.tint(.orange)
                            }
                        }
                        .contextMenu {
                            Button { editing = p } label: { Label("Edit", systemImage: "pencil") }
                            Button(role: .destructive) { deleting = p } label: { Label("Remove from this phone", systemImage: "trash") }
                            if p.createdBySetup {
                                Button(role: .destructive) { destroying = p } label: { Label("Delete the server and its cloud resources", systemImage: "xmark.bin") }
                            }
                        }
                        .accessibilityHint("Connects to this server")
                        .accessibilityAction(named: "Edit") { editing = p }
                        .accessibilityAction(named: "Delete") { deleting = p }
                        .accessibilityAction(named: "Delete server and cloud resources") { if p.createdBySetup { destroying = p } }
                    }
                }
            }
            .listStyle(.plain).screenBackground()
            .overlay {
                if profiles.profiles.isEmpty {
                    // One way forward. Connecting a server you already run is a quiet link, not a second button.
                    ContentUnavailableView {
                        Label("No servers yet", systemImage: "server.rack")
                    } description: {
                        Text("Bordo creates a private server for you in a few minutes. Nothing to install.")
                    } actions: {
                        Button("I already have a Bordo server") { creating = true }.font(.subheadline)
                    }
                }
            }
            .navigationTitle("Bordo")
            .toolbar {
                ToolbarItem(placement: .primaryAction) { Button { creating = true } label: { Image(systemName: "plus") }.accessibilityLabel("Add server") }
            }
            .sheet(isPresented: $creating) { ServerEditView(profile: ServerProfile()) }
            // Guided setup of a brand-new server (Hetzner + Cloudflare), no terminal needed.
            .safeAreaInset(edge: .bottom) {
                Button { settingUp = true } label: { Label("Set up a new server", systemImage: "wand.and.stars") }
                    .buttonStyle(.primary).padding(.horizontal, 16).padding(.vertical, 8)
                    .background(.bar)
                    .accessibilityHint("Creates a private server for you in about 5 minutes")
            }
            .fullScreenCover(isPresented: $settingUp) { SetupFlowHost { settingUp = false } }
            // Deleting a server the setup made works without connecting to it, so a broken server can still be removed.
            .fullScreenCover(item: $destroying) { p in
                RemovalFlowHost(profile: p) { removed in
                    destroying = nil
                    if removed {
                        forget(p)
                    }
                }
            }
            .sheet(item: $editing) { ServerEditView(profile: $0) }
            .confirmationDialog("Remove this server?", isPresented: Binding(get: { deleting != nil }, set: { if !$0 { deleting = nil } }),
                                titleVisibility: .visible, presenting: deleting) { p in
                Button("Remove \(p.displayName)", role: .destructive) { forget(p) }
            } message: { _ in Text("Its saved keys and token are deleted from this phone. The server itself isn't touched.") }
            .task {
                // Reopen straight into the last server, like the web console staying signed in.
                guard !triedAutoConnect else { return }
                triedAutoConnect = true
                // First launch: no servers yet, so offer guided setup instead of an empty list.
                if profiles.profiles.isEmpty { settingUp = true; return }
                if let p = profiles.profiles.first(where: { $0.id.uuidString == lastProfile }), connection.state == .disconnected { start(p) }
            }
        }
    }

    /// Removes a server from this phone, and ends the connection (and its error) if it was the open one.
    private func forget(_ p: ServerProfile) {
        if lastProfile == p.id.uuidString { lastProfile = "" }
        if connection.profile?.id == p.id { Task { await connection.disconnect() } }
        profiles.delete(p)
    }

    private func start(_ p: ServerProfile) {
        lastProfile = p.id.uuidString
        Task { await connection.connect(p) }
    }
}

struct ServerEditView: View {
    @EnvironmentObject var profiles: ProfileStore
    @EnvironmentObject var connection: ConnectionManager
    @Environment(\.dismiss) private var dismiss

    @State var profile: ServerProfile
    @State private var secrets: ServerSecrets
    @State private var portText: String
    @State private var agentPortText: String
    @State private var importing = false
    @State private var message: String?
    @State private var isError = false

    init(profile: ServerProfile) {
        _profile = State(initialValue: profile)
        _secrets = State(initialValue: ServerSecrets.load(profile.id))
        _portText = State(initialValue: String(profile.sshPort))
        _agentPortText = State(initialValue: String(profile.agentPort))
    }

    private var publicLine: String? { SSHKeys.publicLine(stored: secrets.privateKey, passphrase: secrets.passphrase) }

    var body: some View {
        NavigationStack {
            Form {
                if profile.transport == .https {
                    Section("Server") {
                        TextField("Name (optional)", text: $profile.name)
                        TextField("Address, e.g. https://agent.example.com", text: $profile.url)
                            .textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.URL)
                    }
                    Section {
                        TextField("Access client ID", text: $secrets.accessID)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                        SecureField("Access client secret", text: $secrets.accessSecret)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                    } header: {
                        Text("Cloudflare Access")
                    } footer: {
                        Text("A service token that Cloudflare Access accepts for this address. Kept in the Keychain.")
                    }
                } else {
                    Section("Server") {
                        TextField("Name (optional)", text: $profile.name)
                        TextField("Host or IP", text: $profile.host)
                            .textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.URL)
                        TextField("SSH port", text: $portText).keyboardType(.numberPad)
                        TextField("SSH user", text: $profile.username)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                    }

                    Section("Sign in") {
                        Picker("Method", selection: $profile.auth) {
                            ForEach(ServerProfile.Auth.allCases) { Text($0.rawValue).tag($0) }
                        }.pickerStyle(.segmented)

                        if profile.auth == .password {
                            SecureField("Password", text: $secrets.password)
                        } else {
                            keySection
                        }
                    }
                }

                Section {
                    SecureField("Agent token", text: $secrets.agentToken)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                } header: {
                    Text("Agent")
                } footer: {
                    Text("This is BORDO_AGENT_TOKEN from the server's deploy .env. Paste it once; it is kept in the Keychain. Leave blank if the agent runs without one.")
                }

                // SSH is the old way in. Servers Bordo creates never need it, so it is tucked away.
                Section {
                    Toggle("Connect over SSH instead", isOn: Binding(
                        get: { profile.transport == .ssh },
                        set: { profile.transport = $0 ? .ssh : .https }))
                    if profile.transport == .ssh {
                        TextField("Agent port on the server", text: $agentPortText).keyboardType(.numberPad)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                    }
                } header: {
                    Text("Advanced")
                } footer: {
                    Text(profile.transport == .ssh
                         ? "Connects through an SSH tunnel to the machine that runs Bordo."
                         : "Only for a server you run yourself that is reachable by SSH and not by a web address.")
                }

                if let message { Section { if isError { ErrorBanner(message: message) } else { Text(message).font(.footnote) } } }
            }
            .navigationTitle(profile.displayName.isEmpty ? "Add server" : profile.displayName)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) { Button("Save") { save() }.disabled(!canSave) }
            }
            .fileImporter(isPresented: $importing, allowedContentTypes: [.data, .text, .plainText]) { result in
                guard case .success(let url) = result else { return }
                let scoped = url.startAccessingSecurityScopedResource()
                defer { if scoped { url.stopAccessingSecurityScopedResource() } }
                if let text = try? String(contentsOf: url, encoding: .utf8) { secrets.privateKey = text; message = nil }
                else { show("Couldn't read that file as text.", error: true) }
            }
        }
    }

    @ViewBuilder private var keySection: some View {
        if secrets.privateKey.isEmpty {
            Button { secrets.privateKey = SSHKeys.generate(); show("Key created. Add the public key below to ~/.ssh/authorized_keys on the server.", error: false) } label: {
                Label("Generate a new key", systemImage: "key.fill")
            }
            Button { importing = true } label: { Label("Import key file…", systemImage: "square.and.arrow.down") }
            Button {
                if let s = UIPasteboard.general.string, !s.isEmpty { secrets.privateKey = s } else { show("The clipboard is empty.", error: true) }
            } label: { Label("Paste private key", systemImage: "doc.on.clipboard") }
        } else {
            if let line = publicLine {
                VStack(alignment: .leading, spacing: 6) {
                    Text("Public key: add to the server's ~/.ssh/authorized_keys").font(.footnote).foregroundStyle(.secondary)
                    Text(line).font(.system(.caption, design: .monospaced)).textSelection(.enabled)
                    HStack { CopyButton(text: line); ShareLink(item: line) { Label("Share", systemImage: "square.and.arrow.up") }.buttonStyle(.softCompact) }
                }
            } else {
                Text("Private key saved in the Keychain.").font(.footnote).foregroundStyle(.secondary)
            }
            if !secrets.privateKey.hasPrefix(SSHKeys.rawPrefix) {
                SecureField("Key passphrase (if encrypted)", text: $secrets.passphrase)
            }
            Button("Remove key", role: .destructive) { secrets.privateKey = ""; secrets.passphrase = "" }
        }
    }

    private var canSave: Bool { draft.isComplete }

    /// The profile with the text-field ports applied.
    private var draft: ServerProfile {
        var p = profile
        p.sshPort = Int(portText) ?? 0
        p.agentPort = Int(agentPortText) ?? 0
        return p
    }

    private func save() {
        profiles.upsert(draft, secrets: secrets)
        dismiss()
    }

    private func show(_ text: String, error: Bool) { message = text; isError = error }
}

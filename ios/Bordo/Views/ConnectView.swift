import SwiftUI

/// Connect GitHub, add MCP servers (with OAuth sign-in) and manage secrets and services, all from
/// the phone. Pushed from the Server tab; it does not create its own navigation stack.
struct ConnectView: View {
    let api: any ConnectAPI
    var afterAgentRestart: () async -> Void = {}
    /// One list of MCP servers for the whole screen: the GitHub switch, the server list and the catalog all
    /// read and change this one, so they cannot disagree about what is connected.
    @StateObject private var mcp: MCPListModel

    init(api: any ConnectAPI, afterAgentRestart: @escaping () async -> Void = {}) {
        self.api = api
        self.afterAgentRestart = afterAgentRestart
        let session = OAuthWebSession()
        _mcp = StateObject(wrappedValue: MCPListModel(api: api) { url, scheme in
            try await session.authenticate(url: url, callbackScheme: scheme)
        })
    }

    var body: some View {
        List {
            GitHubSection(api: api, mcp: mcp)
            MCPSection(api: api, model: mcp)
            if let m = api as? any ModelLoginAPI {
                ModelSection(api: m)
            }
            if let cf = api as? any CloudflareReconnectAPI {
                CloudflareSection(api: cf, fallbackHost: (api as? AgentClient).flatMap { $0.baseURL.host })
            }
            UpdatesSection(api: api, afterAgentRestart: afterAgentRestart)
            ServicesSection(api: api, afterAgentRestart: afterAgentRestart)
        }
        .navigationTitle("Connect")
        .navigationBarTitleDisplayMode(.inline)
    }
}

// MARK: Model

/// Which model the agent uses, and "Continue with OpenRouter" so nobody has to paste an API key.
private struct ModelSection: View {
    @StateObject private var model: ModelLoginModel
    @Environment(\.openURL) private var openURL

    init(api: any ModelLoginAPI) {
        _model = StateObject(wrappedValue: ModelLoginModel(api: api, open: { UIApplication.shared.open($0) }))
    }

    var body: some View {
        Section {
            switch model.phase {
            case .loading:
                HStack { ProgressView(); Text("Checking the model…").foregroundStyle(.secondary) }
            case .ready(let s):
                row(s)
            case .waiting:
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("Finish signing in to OpenRouter in the browser. This updates by itself.").font(.footnote).foregroundStyle(.secondary)
                }
                Button("Cancel", role: .cancel) { model.cancel() }.font(.footnote)
            case .failed(let message):
                ErrorBanner(message: message).listRowInsets(.init())
                Button("Try again") { Task { await model.load() } }
            case .unsupported:
                Text("Update this server first, then you can sign in to a model provider from here.").font(.footnote).foregroundStyle(.secondary)
            }
        } header: {
            Text("Model")
        } footer: {
            Text("OpenRouter gives you DeepSeek and other models with one sign-in, billed to your own OpenRouter account. Bordo never sees your password, and the key stays on your server.")
        }
        .task { await model.load() }
    }

    @ViewBuilder private func row(_ s: LLMStatus) -> some View {
        switch s.provider {
        case "openrouter":
            Label("Signed in with OpenRouter", systemImage: "checkmark.circle.fill").foregroundStyle(Theme.success)
            if !s.model.isEmpty { Text(s.model).font(.footnote).foregroundStyle(.secondary) }
            Button("Sign out of OpenRouter", role: .destructive) { Task { await model.disconnect() } }
        case "anthropic", "api-key":
            Label(s.provider == "anthropic" ? "Using an Anthropic API key" : "Using an API key", systemImage: "key.fill")
            if !s.model.isEmpty { Text(s.model).font(.footnote).foregroundStyle(.secondary) }
            signInButton(s, title: "Switch to OpenRouter")
        default:
            Label("No model connected", systemImage: "exclamationmark.triangle").foregroundStyle(Theme.warning)
            signInButton(s, title: "Continue with OpenRouter")
        }
    }

    @ViewBuilder private func signInButton(_ s: LLMStatus, title: String) -> some View {
        if s.canSignIn {
            Button(title) { Task { await model.signIn() } }
        } else {
            Text("Sign-in needs this server to have a public address. Paste an API key instead.").font(.footnote).foregroundStyle(.secondary)
        }
    }
}

// MARK: Cloudflare

/// Whether the server can manage its own domains and tunnel, and a button that repairs it with the
/// Cloudflare login the app already has, so nothing has to be copied from a dashboard.
private struct CloudflareSection: View {
    @StateObject private var model: CloudflareReconnectModel
    let fallbackHost: String?

    init(api: any CloudflareReconnectAPI, fallbackHost: String?) {
        _model = StateObject(wrappedValue: CloudflareReconnectModel(api: api))
        self.fallbackHost = fallbackHost
    }

    var body: some View {
        Section {
            switch model.phase {
            case .loading:
                HStack { ProgressView(); Text("Checking Cloudflare…").foregroundStyle(.secondary) }
            case .connected(let source):
                Label("Cloudflare connected", systemImage: "checkmark.circle.fill").foregroundStyle(Theme.success)
                if source == "environment" { Text("Set when the server was installed.").font(.footnote).foregroundStyle(.secondary) }
                Button("Reconnect Cloudflare") { Task { await model.reconnect(fallbackHost: fallbackHost) } }
            case .notConnected:
                Label("Cloudflare is not connected", systemImage: "exclamationmark.triangle").foregroundStyle(Theme.warning)
                Text("The agent cannot put apps on a domain or open the server's tunnel routes yet.").font(.footnote).foregroundStyle(.secondary)
                Button("Reconnect Cloudflare") { Task { await model.reconnect(fallbackHost: fallbackHost) } }
            case .working:
                HStack { ProgressView(); Text("Connecting…").foregroundStyle(.secondary) }
            case .failed(let message):
                ErrorBanner(message: message).listRowInsets(.init())
                Button("Try again") { Task { await model.reconnect(fallbackHost: fallbackHost) } }
            case .unsupported:
                Text("Update this server first, then Cloudflare can be reconnected from here.").font(.footnote).foregroundStyle(.secondary)
            }
        } header: {
            Text("Cloudflare")
        } footer: {
            Text("Uses your Cloudflare sign-in to give the server a narrow token for its own domain and tunnel. It is sent once and not kept on this phone.")
        }
        .task { await model.load() }
    }
}

// MARK: GitHub

private struct GitHubSection: View {
    @StateObject private var model: GitHubConnectModel
    @StateObject private var access: GitHubAgentAccessModel

    init(api: any ConnectAPI, mcp: MCPListModel) {
        let github = GitHubConnectModel(api: api)
        let access = GitHubAgentAccessModel(api: api, mcp: mcp)
        // Connecting GitHub also gives the chat agent access, once; the switch below undoes it.
        github.onConnected = { [weak access] in await access?.autoEnableAfterConnect() }
        _model = StateObject(wrappedValue: github)
        _access = StateObject(wrappedValue: access)
    }

    var body: some View {
        Section {
            switch model.phase {
            case .loading:
                HStack { ProgressView(); Text("Checking GitHub…").foregroundStyle(.secondary) }
            case .connected(let login, let warning):
                Label(login.map { "Connected as \($0)" } ?? "GitHub connected", systemImage: "checkmark.circle.fill")
                    .foregroundStyle(Theme.success)
                if let warning { Text(warning).font(.footnote).foregroundStyle(Theme.warning) }
                Button("Connect a different account") { Task { await model.begin() } }.disabled(!model.deviceReady)
                AgentAccessRows(access: access)
            case .starting:
                HStack { ProgressView(); Text("Asking GitHub for a code…").foregroundStyle(.secondary) }
            case .waiting(let start):
                VStack(alignment: .leading, spacing: 10) {
                    Text("Open GitHub and enter this code:").font(.footnote).foregroundStyle(.secondary)
                    HStack {
                        Text(start.userCode).font(.system(.title, design: .monospaced).weight(.semibold)).textSelection(.enabled)
                        Spacer()
                        CopyButton(text: start.userCode)
                    }
                    if let url = start.verificationURL {
                        Link(destination: url) { Label("Open \(url.host ?? "github.com")\(url.path)", systemImage: "arrow.up.right.square") }
                    } else {
                        Text(start.verificationURI).font(.footnote).textSelection(.enabled)
                    }
                    HStack(spacing: 8) {
                        ProgressView().controlSize(.small)
                        Text("Waiting for you to authorize. This updates by itself.").font(.footnote).foregroundStyle(.secondary)
                    }
                    Button("Cancel", role: .cancel) { model.cancel() }.font(.footnote)
                }
                .padding(.vertical, 4)
            case .idle:
                if model.deviceReady {
                    Button { Task { await model.begin() } } label: { Label("Connect with GitHub", systemImage: "link") }
                        .disabled(model.busy)
                } else {
                    Text("One-tap GitHub login is not available on this server (it was configured with a GitHub OAuth App that has no Device Flow). Paste a token instead.")
                        .font(.footnote).foregroundStyle(.secondary)
                }
            }

            if let e = model.error { ErrorBanner(message: e).listRowInsets(.init()) }

            if case .waiting = model.phase {} else if case .starting = model.phase {} else {
                DisclosureGroup("Use a personal access token", isExpanded: $model.showToken) {
                    SecureField("ghp_…", text: $model.token)
                        .textContentType(.password)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    Text("Classic token with repo, workflow and write:packages. It is sent once and not kept on this phone.")
                        .font(.caption).foregroundStyle(.secondary)
                    Button("Save token") { Task { await model.saveToken() } }
                        .disabled(model.token.trimmingCharacters(in: .whitespaces).isEmpty || model.busy)
                }
            }
        } header: {
            Text("GitHub")
        } footer: {
            Text("One sign-in for everything: Bordo builds in GitHub Actions and opens pull requests with it, and the chat agent can use it too.")
        }
        .confirmationDialog("Stop the chat agent using GitHub?", isPresented: $access.confirmRemove, titleVisibility: .visible) {
            Button("Remove GitHub from the agent", role: .destructive) { Task { await access.confirmDisable() } }
            Button("Keep it", role: .cancel) { access.cancelRemove() }
        } message: {
            Text("The agent forgets its GitHub server. Bordo's own GitHub connection, for builds and pull requests, is not affected.")
        }
        .task { await model.load() }
        // Restarts when a new code appears; cancelled when the screen goes away.
        .task(id: waitingCode) { await model.runPolling() }
    }

    private var waitingCode: String {
        if case .waiting(let s) = model.phase { return s.userCode }
        return ""
    }
}

/// "Let the chat agent use GitHub": the switch, what it did, and the fixes for a server that is not using
/// Bordo's login.
private struct AgentAccessRows: View {
    @ObservedObject var access: GitHubAgentAccessModel

    var body: some View {
        Toggle(isOn: Binding(get: { access.isOn }, set: { on in Task { await access.toggle(to: on) } })) {
            VStack(alignment: .leading, spacing: 3) {
                Text("Let the chat agent use GitHub")
                Text("It reads your repositories, issues and pull requests. Anything that changes something asks for your approval.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
        .disabled(!access.canToggle)

        if access.working {
            HStack(spacing: 8) { ProgressView().controlSize(.small); Text("Working…").font(.footnote).foregroundStyle(.secondary) }
        }
        if access.loginMissing {
            Text("The agent cannot find Bordo's GitHub login. Connect GitHub again, then turn this on.")
                .font(.footnote).foregroundStyle(Theme.warning)
        }
        if let n = access.notice { Label(n, systemImage: "checkmark.circle").font(.footnote).foregroundStyle(Theme.success) }
        if let e = access.error { ErrorBanner(message: e).listRowInsets(.init()) }

        if access.usesSeparateToken {
            VStack(alignment: .leading, spacing: 6) {
                Text("Uses a separate token").font(.footnote.weight(.medium))
                Text("The agent's GitHub server has its own pasted token. Switch it to the sign-in above to keep one credential.")
                    .font(.caption).foregroundStyle(.secondary)
                Button("Use Bordo's GitHub login instead") { Task { await access.switchToBordoLogin() } }
                    .font(.footnote.weight(.medium)).disabled(access.working)
            }
        }

        if access.needsAttention {
            VStack(alignment: .leading, spacing: 6) {
                if let m = access.attentionMessage { Text(m).font(.caption).foregroundStyle(Theme.danger) }
                DisclosureGroup("Use a personal access token instead", isExpanded: $access.showToken) {
                    SecureField("ghp_…", text: $access.token)
                        .textContentType(.password)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    Text("Classic token with repo, read:org and gist. It is sent once and not kept on this phone.")
                        .font(.caption).foregroundStyle(.secondary)
                    Button("Use this token") { Task { await access.replaceWithToken() } }
                        .disabled(access.token.trimmingCharacters(in: .whitespaces).isEmpty || access.working)
                }
            }
        }
    }
}

// MARK: MCP servers

private struct MCPSection: View {
    let api: any ConnectAPI
    @ObservedObject var model: MCPListModel
    @State private var adding = false

    var body: some View {
        Section {
            if let e = model.error { ErrorBanner(message: e).listRowInsets(.init()) }
            if let n = model.notice { Label(n, systemImage: "checkmark.circle").font(.footnote).foregroundStyle(Theme.success) }
            if model.loaded && model.servers.isEmpty {
                Text("No MCP servers yet. Pick one from the catalog to give the agent more tools: GitHub, Notion, Linear, Stripe and more.")
                    .font(.footnote).foregroundStyle(.secondary)
            }
            ForEach(model.servers) { s in
                MCPRow(server: s, busy: model.working.contains(s.name),
                       signIn: { Task { await model.signIn(s) } },
                       reconnect: { Task { await model.reconnect(s) } })
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        if s.canDelete { Button("Remove", role: .destructive) { Task { await model.delete(s) } } }
                    }
            }
            NavigationLink {
                CatalogView(api: api, mcp: model)
            } label: {
                Label("Add from catalog", systemImage: "square.grid.2x2.fill").font(.headline)
            }
            Button { adding = true } label: {
                Label("Add a custom server", systemImage: "slider.horizontal.3").font(.footnote)
            }
            .foregroundStyle(.secondary)
        } header: {
            Text("MCP servers")
        } footer: {
            Text("Tools that change something outside Bordo ask for your approval each time, unless you turn on auto-approve for a server you trust.")
        }
        .task { await model.load() }
        .sheet(isPresented: $adding) { AddMCPServerSheet(model: model) }
    }
}

private struct MCPRow: View {
    let server: MCPServer
    let busy: Bool
    let signIn: () -> Void
    let reconnect: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Text(server.name).font(.headline)
                Spacer()
                if busy { ProgressView().controlSize(.small) } else { badge }
            }
            Text(server.url).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
            if server.state == .connected {
                Text("\(server.tools) tool\(server.tools == 1 ? "" : "s")" + (server.autoApprove ? " · auto-approve on" : ""))
                    .font(.caption).foregroundStyle(.secondary)
            }
            if server.needsSignIn {
                Button("Sign in", action: signIn).buttonStyle(.softCompact)
            }
            if !server.error.isEmpty && server.state != .connected {
                Text(server.error).font(.caption).foregroundStyle(Theme.danger)
            }
        }
        .contextMenu {
            Button("Reconnect", systemImage: "arrow.clockwise", action: reconnect)
            if server.auth == .oauth { Button("Sign in again", systemImage: "person.badge.key", action: signIn) }
        }
    }

    @ViewBuilder private var badge: some View {
        let tone: Tone = {
            switch server.state {
            case .connected: return .success
            case .connecting, .restarting, .needsAuth: return .warning
            case .failed: return .danger
            case .disabled, .unknown: return .neutral
            }
        }()
        let c = tone.color
        HStack(spacing: 5) {
            Image(systemName: tone.icon).font(.caption2)
            Text(server.state.label).font(.caption.weight(.semibold)).foregroundStyle(c)
        }
        .padding(.horizontal, 9).padding(.vertical, 4)
        .background(tone.tint, in: Capsule())
    }
}

private struct AddMCPServerSheet: View {
    @ObservedObject var model: MCPListModel
    @Environment(\.dismiss) private var dismiss
    @State private var showProblems = false

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Name (for example github)", text: $model.draft.name)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    TextField("https://…", text: $model.draft.url)
                        .keyboardType(.URL).textContentType(.URL)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                } footer: { Text("For your own server or one that is not in the catalog. The popular ones are in the catalog and need no address or header. A server that signs in with your account: add it without a token, then tap Sign in.") }

                Section("Access token (optional)") {
                    SecureField("Bearer token", text: $model.draft.bearerToken)
                        .textContentType(.password).textInputAutocapitalization(.never).autocorrectionDisabled()
                    Text("Sent to the server, stored encrypted there, and never shown again.").font(.caption).foregroundStyle(.secondary)
                }

                DisclosureGroup("Advanced") {
                    TextField("Custom header name", text: $model.draft.headerName)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    SecureField("Custom header value", text: $model.draft.headerValue)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    TextField("OAuth client id", text: $model.draft.clientID)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    SecureField("OAuth client secret", text: $model.draft.clientSecret)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    Text("Only needed when the server does not register apps by itself (Google, for example, wants a client id from your Cloud Console).")
                        .font(.caption).foregroundStyle(.secondary)
                }

                Section {
                    Toggle("Auto-approve this server's tools", isOn: $model.draft.autoApprove)
                } footer: { Text("Leave this off unless you trust the server completely. When on, the agent can use its write tools without asking you.") }

                if showProblems && !model.draft.isValid {
                    Section { ForEach(model.draft.problems, id: \.self) { Text($0).font(.footnote).foregroundStyle(Theme.danger) } }
                }
                if let e = model.error { Section { ErrorBanner(message: e).listRowInsets(.init()) } }
            }
            .navigationTitle("Add a custom server")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { model.draft = MCPDraft(); dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Add") {
                        guard model.draft.isValid else { showProblems = true; return }
                        Task { if await model.add() { dismiss() } }
                    }
                    .disabled(model.adding)
                }
            }
        }
    }
}

// MARK: Secrets and services

private struct ServicesSection: View {
    @StateObject private var model: ServicesModel
    @State private var confirm: String?

    init(api: any ConnectAPI, afterAgentRestart: @escaping () async -> Void) {
        _model = StateObject(wrappedValue: ServicesModel(api: api, afterAgentRestart: afterAgentRestart))
    }

    var body: some View {
        Section {
            if let e = model.error { ErrorBanner(message: e).listRowInsets(.init()) }
            if let s = model.secrets { secretsRows(s) }
            if let st = model.status { serviceRows(st) }
            if let n = model.notice { Text(n).font(.footnote).foregroundStyle(.secondary) }
        } header: {
            Text("Secrets & services")
        } footer: {
            if model.secrets?.isLocal == true {
                Text("Secrets are stored encrypted on your server and read when a service starts.")
            } else {
                Text("Secrets live in Infisical and are read when a service starts. After you change one there, restart the service that uses it.")
            }
        }
        .task { await model.load() }
        .confirmationDialog(confirm.map { "Restart \($0)?" } ?? "", isPresented: Binding(get: { confirm != nil }, set: { if !$0 { confirm = nil } }), titleVisibility: .visible) {
            if let name = confirm {
                Button("Restart \(name)", role: .destructive) { Task { await model.restart(name) } }
            }
        } message: {
            if confirm == "bordo-agent" { Text("The agent restarts, so the chat disconnects for a few seconds and any running task is interrupted.") }
            else if confirm == "bordod" { Text("The control plane is unavailable for a few seconds. Running apps are not affected.") }
            else if confirm == "bordo-console" { Text("The web console is unavailable for a few seconds.") }
            else { Text("The tunnel drops for a few seconds.") }
        }
    }

    @ViewBuilder private func secretsRows(_ s: OpsSecrets) -> some View {
        if !s.configured {
            Label("No secret store is set up on this server.", systemImage: "exclamationmark.triangle").foregroundStyle(Theme.warning)
        } else if let e = s.error {
            Label(e, systemImage: "exclamationmark.triangle").font(.footnote).foregroundStyle(Theme.danger)
        } else if s.missingRequired.isEmpty {
            Label("All required secrets are present", systemImage: "checkmark.shield").foregroundStyle(Theme.success)
        } else {
            Label("Missing: " + s.missingRequired.map(\.name).joined(separator: ", "), systemImage: "exclamationmark.triangle")
                .font(.footnote).foregroundStyle(Theme.danger)
        }
        let optionalPresent = s.optional.filter(\.present).map(\.name)
        if !optionalPresent.isEmpty {
            Text("Also set: " + optionalPresent.joined(separator: ", ")).font(.caption).foregroundStyle(.secondary)
        }
        if !s.isLocal, let url = s.infisicalURL {
            Link(destination: url) { Label("Open Infisical to edit secrets", systemImage: "key") }
        }
    }

    @ViewBuilder private func serviceRows(_ st: OpsStatus) -> some View {
        ForEach(st.services) { svc in
            HStack {
                VStack(alignment: .leading, spacing: 2) {
                    Text(svc.name)
                    Text(svc.state.isEmpty ? "unknown" : svc.state).font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                if model.restarting.contains(svc.name) {
                    ProgressView().controlSize(.small)
                } else if st.canRestart(svc.name) {
                    Button("Restart") { confirm = svc.name }.buttonStyle(.softCompact)
                }
            }
        }
        if !st.supervisor {
            VStack(alignment: .leading, spacing: 4) {
                Label("Restart from the app is off", systemImage: "arrow.clockwise.circle").font(.footnote.weight(.medium))
                Text("Enable the optional supervisor on the server (docker compose --profile supervisor up -d) to restart services from here. It holds Docker access, so it is off by default. See docs/guides/secrets.md.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
    }
}

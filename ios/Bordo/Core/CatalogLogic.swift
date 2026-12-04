import Foundation

// View-model logic for the MCP catalog: one tap connects a server, with sign-in when it needs one.
// It reuses the MCP list model's sign-in step, so the browser and the state check are the same code
// as the Sign in button, and it talks to a `ConnectAPI`, so tests drive it with a fake.

@MainActor
final class CatalogModel: ObservableObject {
    @Published private(set) var entries: [CatalogEntry] = []
    @Published private(set) var loaded = false
    /// Entries being added or signed in right now.
    @Published private(set) var working: Set<String> = []
    /// The last thing that went wrong for an entry, shown under its row. Cleared by the next attempt.
    @Published private(set) var rowErrors: [String: String] = [:]
    /// Why the catalog itself could not be loaded.
    @Published var error: String?
    @Published var search = ""

    /// The token sheet: which entry it is for, and what has been typed. The token is cleared the
    /// moment the request is built.
    @Published var tokenEntry: CatalogEntry?
    @Published var token = ""
    @Published var tokenError: String?
    @Published private(set) var submittingToken = false

    /// The GitHub login screen's model, reused so the code, the polling and the "app was backgrounded"
    /// handling are the ones the GitHub section already has.
    let github: GitHubConnectModel
    /// Set while the GitHub login sheet is up: the entry that is waiting for the person to authorize.
    @Published var githubFlowEntry: CatalogEntry?
    private var flowEntryID: String?
    /// The entry whose GitHub login is in progress, kept across a rebuild of this screen (the SSH tunnel is
    /// rebuilt when the app returns from github.com), the way `GitHubConnectModel.pending` keeps the code.
    static var pendingGitHubEntry: String?

    private let api: any ConnectAPI
    let mcp: MCPListModel

    init(api: any ConnectAPI, mcp: MCPListModel, github: GitHubConnectModel? = nil) {
        self.api = api; self.mcp = mcp
        self.github = github ?? GitHubConnectModel(api: api)
    }

    // MARK: Reading

    func load() async {
        do { entries = try await api.mcpCatalog(); error = nil } catch { self.error = error.localizedDescription }
        await mcp.load()
        loaded = true
    }

    var groups: [CatalogGroup] { CatalogEntry.grouped(entries, matching: search) }

    /// What a row shows. The live server list wins over the catalog's snapshot, because the list is
    /// refreshed after every change and the catalog is not.
    func status(of e: CatalogEntry) -> CatalogRowStatus {
        if working.contains(e.id) || mcp.working.contains(e.id) { return .working }
        if !e.isSupported { return .unsupported }
        let live = server(for: e)
        let state = live?.state ?? (e.installed ? e.state ?? .connected : nil)
        guard let state else {
            if let m = rowErrors[e.id] { return .failed(m) }
            return .available
        }
        switch state {
        case .connected: return .connected(tools: live?.tools)
        case .needsAuth:
            // A failed sign-in leaves the server here: say why, but keep Sign in tappable.
            if let m = rowErrors[e.id] { return .failed(m) }
            return .needsSignIn
        case .failed:
            let m = rowErrors[e.id] ?? live?.error ?? ""
            return .failed(m.isEmpty ? "Could not connect." : m)
        case .connecting, .restarting: return .working
        case .disabled: return .added("disabled")
        case .unknown(let raw): return .added(raw.isEmpty ? "added" : raw)
        }
    }

    /// The server this entry became: added from the catalog (named after the entry) or by the same address.
    private func server(for e: CatalogEntry) -> MCPServer? {
        mcp.servers.first { $0.name == e.id } ?? mcp.servers.first { !e.url.isEmpty && $0.url == e.url }
    }

    // MARK: Tapping

    /// One tap. Not added: connect it (token entries ask for the token first). Added and waiting for
    /// sign-in: sign in. Anything else: nothing, because a tap must never remove or change a working server.
    func tap(_ e: CatalogEntry) async {
        guard e.isSupported, !working.contains(e.id), !mcp.working.contains(e.id) else { return }
        switch status(of: e) {
        case .available:
            switch e.auth {
            case .token: openTokenSheet(e)
            case .github: await connectGitHub(e)
            default: await connect(e, token: nil)
            }
        case .needsSignIn:
            // GitHub has no OAuth step of its own: signing in again means making sure Bordo's GitHub login is there.
            if e.auth == .github { await connectGitHub(e) } else { await signIn(e) }
        case .failed:
            // Added but broken, or a sign-in that failed: retry the part that applies.
            if e.auth == .github {
                await connectGitHub(e)
            } else if let s = server(for: e) {
                if s.needsSignIn { await signIn(e) } else { await reconnect(s, entry: e) }
            } else if e.auth == .token {
                openTokenSheet(e)
            } else {
                await connect(e, token: nil)
            }
        case .connected, .added, .working, .unsupported:
            break
        }
    }

    func openTokenSheet(_ e: CatalogEntry) {
        token = ""; tokenError = nil; tokenEntry = e
    }

    func cancelTokenSheet() {
        token = ""; tokenError = nil; tokenEntry = nil
    }

    /// Sends the token typed in the sheet. The field is emptied before the request leaves, whatever
    /// the outcome: after a failure the person retypes it, which beats keeping it around.
    @discardableResult
    func submitToken() async -> Bool {
        guard let e = tokenEntry, !submittingToken else { return false }
        let t = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty else { return false }
        token = ""
        submittingToken = true; tokenError = nil
        defer { submittingToken = false }
        let ok = await connect(e, token: t, reportOnRow: false)
        if ok {
            tokenEntry = nil
        } else {
            tokenError = rowErrors[e.id] ?? "Could not add \(e.name)."
        }
        return ok
    }

    // MARK: Doing

    /// Adds the entry; when the new server needs signing in, does that straight away. Returns whether
    /// the server was added (a cancelled or failed sign-in still counts: the server is in the list and
    /// its row offers Sign in).
    @discardableResult
    private func connect(_ e: CatalogEntry, token: String?, reportOnRow: Bool = true) async -> Bool {
        working.insert(e.id); rowErrors[e.id] = nil
        var added = false
        do {
            // A pasted token replaces whatever is there, for example a GitHub server that Bordo's own login could not
            // sign in: the agent refuses a second server with the same name, so remove the old one first.
            if token != nil, let existing = mcp.servers.first(where: { $0.name == e.id }), existing.canDelete {
                await mcp.delete(existing)
                if let m = mcp.error { mcp.error = nil; throw AgentError(status: 0, message: m) }
            }
            let s = try await api.mcpAddFromCatalog(id: e.id, token: token)
            added = true
            mcp.apply(s)
            if s.needsSignIn {
                switch await mcp.performSignIn(s) {
                case .signedIn, .cancelled: break
                case .failed(let message): rowErrors[e.id] = message
                }
            }
        } catch {
            rowErrors[e.id] = error.localizedDescription
        }
        working.remove(e.id)
        await refresh()
        return added
    }

    // MARK: GitHub: reuse Bordo's own login

    /// Rows that can fall back to a pasted token: GitHub, when Bordo's login did not work out.
    func offersToken(_ e: CatalogEntry) -> Bool {
        guard e.auth == .github, e.token != nil else { return false }
        switch status(of: e) {
        case .failed, .needsSignIn: return true
        default: return false
        }
    }

    /// One tap on GitHub. Connected already: add the server, which uses that login. Not connected: run the
    /// device flow (the sheet), and add the server when it finishes. Device flow unavailable: ask for a token.
    private func connectGitHub(_ e: CatalogEntry) async {
        working.insert(e.id); rowErrors[e.id] = nil
        github.error = nil
        await github.load()
        let statusUnreadable = github.error != nil
        github.error = nil
        switch github.phase {
        case .connected:
            await attachGitHub(e)
            if githubFlowEntry != nil { return } // the add found GitHub not connected after all: the sheet took over
        case .waiting:
            startGitHubFlow(e) // a flow is already running (resumed): show it
            return
        case .starting:
            working.remove(e.id); return
        case .idle, .loading:
            if statusUnreadable {
                // Could not read the login state: the add itself will say whether GitHub is connected.
                await attachGitHub(e)
                if githubFlowEntry != nil { return }
            } else if !github.deviceReady {
                working.remove(e.id)
                openTokenSheet(e)
                return
            } else {
                await github.begin()
                guard case .waiting = github.phase else {
                    rowErrors[e.id] = github.error ?? "Could not start the GitHub login."
                    github.error = nil
                    working.remove(e.id); await refresh(); return
                }
                startGitHubFlow(e)
                return // the sheet takes over; driveGitHubFlow() finishes the job
            }
        }
        working.remove(e.id)
        await refresh()
    }

    private func startGitHubFlow(_ e: CatalogEntry) {
        flowEntryID = e.id
        Self.pendingGitHubEntry = e.id
        githubFlowEntry = e
    }

    /// Adds the GitHub server (it authenticates with Bordo's GitHub login) or reconnects the one that exists.
    /// Returns whether the agent accepted it; a server that came back needing sign-in is reported on the row.
    @discardableResult
    private func attachGitHub(_ e: CatalogEntry, afterLogin: Bool = false) async -> Bool {
        do {
            let s: MCPServer
            if let existing = server(for: e) { s = try await api.mcpReconnect(existing.name) } else { s = try await api.mcpAddFromCatalog(id: e.id, token: nil) }
            mcp.apply(s)
            switch s.state {
            case .needsAuth, .failed:
                // Typically: GitHub's MCP server did not accept the login. The row offers a personal access token.
                rowErrors[e.id] = s.error.isEmpty ? "GitHub did not accept the connected login." : s.error
            default: break
            }
            return true
        } catch {
            if (error as? CatalogAddError)?.isGitHubNotConnected == true {
                if afterLogin {
                    rowErrors[e.id] = "GitHub still shows as not connected. Try again."
                } else {
                    // Not connected after all: log in, or ask for a token when this server cannot do the device flow.
                    await github.load()
                    if github.deviceReady {
                        await github.begin()
                        if case .waiting = github.phase { startGitHubFlow(e); return false }
                        rowErrors[e.id] = github.error ?? "Could not start the GitHub login."
                        github.error = nil
                    } else {
                        working.remove(e.id)
                        openTokenSheet(e)
                    }
                }
                return false
            }
            rowErrors[e.id] = error.localizedDescription
            return false
        }
    }

    /// Polls the GitHub login until it ends, then finishes the add. Run it from the sheet's `.task`, so it
    /// stops when the screen goes away; the flow then stays pending and `resumePendingGitHub()` picks it up.
    func driveGitHubFlow() async {
        guard let e = githubFlowEntry else { return }
        await github.runPolling()
        if Task.isCancelled { return }
        guard flowEntryID == e.id else { return } // cancelled from the sheet meanwhile
        if case .waiting = github.phase { return }
        await finishGitHubFlow(e)
    }

    private func finishGitHubFlow(_ e: CatalogEntry) async {
        let phase = github.phase
        Self.pendingGitHubEntry = nil
        flowEntryID = nil
        githubFlowEntry = nil
        switch phase {
        case .connected:
            await attachGitHub(e, afterLogin: true)
        case .idle:
            // Denied, expired or failed carry a message; a cancel does not, and is not an error.
            if let m = github.error { rowErrors[e.id] = m; github.error = nil }
        default: break
        }
        working.remove(e.id)
        await refresh()
    }

    /// The person closed the sheet (or tapped Cancel). Not an error: the row goes back to its previous state.
    func dismissGitHubFlow() {
        guard let id = flowEntryID else { githubFlowEntry = nil; return }
        if case .waiting = github.phase { github.cancel() }
        if case .waiting = github.phase {} else {
            Self.pendingGitHubEntry = nil; flowEntryID = nil; githubFlowEntry = nil
            working.remove(id)
        }
    }

    /// After the app comes back from github.com the screen may have been rebuilt. If a login was in progress,
    /// show its sheet again (or finish the add if the login already completed while the app was away).
    func resumePendingGitHub() async {
        guard githubFlowEntry == nil, let id = Self.pendingGitHubEntry,
              let e = entries.first(where: { $0.id == id }) else { return }
        await github.load()
        switch github.phase {
        case .waiting:
            working.insert(e.id)
            startGitHubFlow(e)
        case .connected:
            Self.pendingGitHubEntry = nil
            working.insert(e.id)
            await attachGitHub(e, afterLogin: true)
            working.remove(e.id)
            await refresh()
        default:
            Self.pendingGitHubEntry = nil
        }
    }

    private func signIn(_ e: CatalogEntry) async {
        guard let s = server(for: e) else { return }
        working.insert(e.id); rowErrors[e.id] = nil
        switch await mcp.performSignIn(s) {
        case .signedIn, .cancelled: break
        case .failed(let message): rowErrors[e.id] = message
        }
        working.remove(e.id)
        await refresh()
    }

    private func reconnect(_ s: MCPServer, entry e: CatalogEntry) async {
        working.insert(e.id); rowErrors[e.id] = nil
        await mcp.reconnect(s)
        if let m = mcp.error { rowErrors[e.id] = m; mcp.error = nil }
        working.remove(e.id)
        await refresh()
    }

    /// After any change: the catalog (for `installed`) and the server list the rest of the screen shows.
    private func refresh() async {
        if let fresh = try? await api.mcpCatalog() { entries = fresh }
        await mcp.load()
    }
}

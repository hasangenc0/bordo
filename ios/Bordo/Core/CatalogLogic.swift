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

    private let api: any ConnectAPI
    let mcp: MCPListModel

    init(api: any ConnectAPI, mcp: MCPListModel) {
        self.api = api; self.mcp = mcp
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
            if e.auth == .token { openTokenSheet(e) } else { await connect(e, token: nil) }
        case .needsSignIn:
            await signIn(e)
        case .failed:
            // Added but broken, or a sign-in that failed: retry the part that applies.
            if let s = server(for: e) {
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

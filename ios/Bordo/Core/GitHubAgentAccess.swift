import Foundation

// One GitHub sign-in serves both Bordo's own work (builds, pull requests) and the chat agent. The agent's
// GitHub MCP server borrows Bordo's login, so "can the chat agent use GitHub" is a switch next to the
// login, not a second sign-in. This model owns that switch: the server list it reads is the MCP list
// the rest of the Connect screen shows, so the catalog's GitHub row and the switch never disagree.

/// A flag kept on the phone. The default is `UserDefaults`; tests pass an in-memory one.
struct FlagStore {
    var get: () -> Bool
    var set: (Bool) -> Void

    static func defaults(_ key: String, _ store: UserDefaults = .standard) -> FlagStore {
        FlagStore(get: { store.bool(forKey: key) }, set: { store.set($0, forKey: key) })
    }
}

@MainActor
final class GitHubAgentAccessModel: ObservableObject {
    static let serverName = "github"

    @Published private(set) var working = false
    @Published var error: String?
    /// A quiet line after the agent was given access automatically.
    @Published var notice: String?
    /// Turning the switch off asks first: it makes the agent forget the server.
    @Published var confirmRemove = false
    /// The agent said it cannot find Bordo's GitHub login (409 `github_not_connected`). The switch stays off
    /// until the login is connected again.
    @Published private(set) var loginMissing = false
    /// The personal-access-token fallback field. Cleared as soon as it has been sent.
    @Published var token = ""
    @Published var showToken = false

    let mcp: MCPListModel
    private let api: any ConnectAPI
    /// Set when the person turns the switch off on purpose, so connecting GitHub again does not turn it back on.
    private let declined: FlagStore

    init(api: any ConnectAPI, mcp: MCPListModel,
         declined: FlagStore = .defaults("githubAgentAccessDeclined")) {
        self.api = api; self.mcp = mcp; self.declined = declined
    }

    // MARK: What the screen shows

    var server: MCPServer? { mcp.servers.first { $0.name == Self.serverName } }
    var isOn: Bool { server != nil }
    var canToggle: Bool { !working && !loginMissing }
    /// A server that was added with its own pasted token instead of Bordo's login.
    var usesSeparateToken: Bool { server?.auth == .header }
    /// Added, but not working: GitHub's MCP did not take the login, or the connection failed.
    var needsAttention: Bool {
        guard let s = server else { return false }
        return s.state == .needsAuth || s.state == .failed
    }
    var attentionMessage: String? {
        guard needsAttention, let m = server?.error, !m.isEmpty else { return nil }
        return m
    }

    // MARK: The switch

    /// The switch was flipped. On adds at once; off asks first.
    func toggle(to on: Bool) async {
        if on {
            declined.set(false)
            await enable()
        } else if isOn {
            confirmRemove = true
        }
    }

    func enable() async {
        guard !working else { return }
        working = true; error = nil; notice = nil
        defer { working = false }
        await addWithBordoLogin()
    }

    func cancelRemove() { confirmRemove = false }

    /// After the person confirmed: the agent forgets the server. Bordo's own GitHub connection is untouched.
    func confirmDisable() async {
        confirmRemove = false
        guard !working, isOn else { return }
        working = true; error = nil; notice = nil
        defer { working = false }
        do {
            try await api.mcpDelete(Self.serverName)
            declined.set(true)
        } catch {
            self.error = error.localizedDescription
        }
        await mcp.load() // the list is the truth: a failed delete leaves the switch on
    }

    // MARK: Right after connecting

    /// GitHub was just connected (the browser flow finished, or a token was saved). Give the chat agent access
    /// too, once. Never blocks or undoes the connection: a failure leaves the switch off with the reason.
    func autoEnableAfterConnect() async {
        loginMissing = false
        guard !working, !declined.get() else { return }
        await mcp.load()
        guard server == nil else { return }
        working = true; error = nil; notice = nil
        defer { working = false }
        if await addWithBordoLogin(), isOn, !needsAttention {
            notice = "The chat agent can now use GitHub."
        }
    }

    // MARK: Fixing a server

    /// A server that uses its own pasted token: replace it with Bordo's login so there is one credential.
    func switchToBordoLogin() async {
        guard usesSeparateToken, !working else { return }
        working = true; error = nil; notice = nil
        defer { working = false }
        do { try await api.mcpDelete(Self.serverName) } catch {
            self.error = error.localizedDescription
            return
        }
        await mcp.load()
        if !(await addWithBordoLogin()) && error != nil {
            error = "The separate token was removed, but Bordo's login could not be added: " + (error ?? "")
        }
    }

    /// The fallback when GitHub's MCP server does not accept Bordo's login: a classic personal access token.
    func replaceWithToken() async {
        let t = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty, !working else { return }
        token = "" // gone from the field before the request leaves, whatever happens next
        working = true; error = nil; notice = nil
        defer { working = false }
        do {
            if server != nil { try await api.mcpDelete(Self.serverName) }
            let s = try await api.mcpAddFromCatalog(id: Self.serverName, token: t)
            mcp.apply(s)
            showToken = false
            declined.set(false)
        } catch {
            self.error = error.localizedDescription
        }
        await mcp.load()
    }

    /// The agent can find the login again (the person reconnected GitHub).
    func loginRestored() { loginMissing = false }

    // MARK: Internals

    /// Adds the server (it authenticates with Bordo's GitHub login). Returns whether the agent accepted it.
    @discardableResult
    private func addWithBordoLogin() async -> Bool {
        do {
            let s = try await api.mcpAddFromCatalog(id: Self.serverName, token: nil)
            mcp.apply(s)
            loginMissing = false
            await mcp.load()
            return true
        } catch let e as CatalogAddError where e.isGitHubNotConnected {
            loginMissing = true
            error = e.message
        } catch let e as CatalogAddError where e.status == 409 {
            // Already there (the catalog added it a moment ago): nothing to do but show it.
            await mcp.load()
            return true
        } catch {
            self.error = error.localizedDescription
        }
        return false
    }
}

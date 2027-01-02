import Foundation

// View-model logic for the Connect screens. Everything here talks to a `ConnectAPI` and takes its
// sleeping and its browser as closures, so tests drive it without a network, a clock or a UI.

typealias Sleeper = @Sendable (Duration) async -> Void
let realSleep: Sleeper = { try? await Task.sleep(for: $0) }

// MARK: GitHub

@MainActor
final class GitHubConnectModel: ObservableObject {
    enum Phase: Equatable {
        case loading
        case idle
        case starting
        case waiting(DeviceStart)
        case connected(login: String?, warning: String?)
    }

    @Published private(set) var phase: Phase = .loading
    @Published private(set) var deviceReady = false
    @Published private(set) var busy = false
    @Published var error: String?
    @Published var showToken = false
    /// Bound to a SecureField. Cleared as soon as it has been sent.
    @Published var token = ""

    /// A flow in progress. Going to github.com to enter the code suspends the app; when it comes back
    /// the SSH tunnel is rebuilt, which rebuilds this screen. The code (short-lived, shown on screen
    /// anyway) is kept in memory so the new model can pick the flow up instead of losing it.
    struct PendingFlow: Equatable { let start: DeviceStart; let deadline: Date }
    static var pending: PendingFlow?

    /// Called once each time GitHub becomes connected through this model: the browser flow finished, a token
    /// was saved, or the app came back from github.com and found the flow already done. Not called for a
    /// plain refresh of an already-connected login, so what it triggers happens once, not on every load.
    var onConnected: (@MainActor () async -> Void)?

    private let api: any ConnectAPI
    private let sleep: Sleeper
    private let now: () -> Date
    private var deadline: Date?
    private(set) var transientFailures = 0

    init(api: any ConnectAPI, sleep: @escaping Sleeper = realSleep, now: @escaping () -> Date = Date.init) {
        self.api = api; self.sleep = sleep; self.now = now
    }

    func load() async {
        do {
            let s = try await api.githubStatus()
            deviceReady = s.deviceReady
            if !s.deviceReady { showToken = true }
            // A flow already in progress keeps its code on screen.
            if case .waiting = phase { return }
            if !s.connected, let p = Self.pending, p.deadline > now() {
                deadline = p.deadline
                phase = .waiting(p.start)
                return
            }
            let hadFlow = Self.pending != nil
            Self.pending = nil
            if s.connected {
                phase = .connected(login: s.login, warning: s.tokenValid == false ? "GitHub no longer accepts the saved token. Connect again." : nil)
                // Connected: make sure the chat agent has GitHub too (once, never against a "no" the person
                // gave). It covers a flow that finished while the app was away and a login made elsewhere,
                // such as in the chat or with the CLI.
                _ = hadFlow
                await onConnected?()
            } else {
                phase = .idle
            }
        } catch {
            if case .loading = phase { phase = .idle }
            self.error = error.localizedDescription
        }
    }

    func begin() async {
        guard !busy else { return }
        busy = true; error = nil; phase = .starting
        defer { busy = false }
        do {
            let start = try await api.githubDeviceStart()
            guard !start.userCode.isEmpty else { throw AgentError(status: 0, message: "GitHub did not return a code. Try again.") }
            let end = now().addingTimeInterval(TimeInterval(start.expiresIn + 30))
            deadline = end
            Self.pending = PendingFlow(start: start, deadline: end)
            transientFailures = 0
            phase = .waiting(start)
        } catch {
            phase = .idle
            self.error = error.localizedDescription
        }
    }

    /// One poll. Returns true when the flow reached an end (connected or failed).
    @discardableResult
    func pollOnce() async -> Bool {
        guard case .waiting = phase else { return true }
        if let d = deadline, now() > d {
            Self.pending = nil
            phase = .idle; error = "The code expired. Start again."
            return true
        }
        let st: DeviceStatus
        do { st = try await api.githubDeviceStatus() } catch {
            // A dropped tunnel, a restart, a backgrounded app: keep waiting, the code is still valid.
            transientFailures += 1
            return false
        }
        transientFailures = 0
        if st.kind != .pending { Self.pending = nil }
        switch st.kind {
        case .pending: return false
        case .connected:
            phase = .connected(login: st.login, warning: st.warning)
            await load()
            await onConnected?()
            return true
        case .expired:
            phase = .idle; error = "The code expired. Start again."; return true
        case .denied:
            phase = .idle; error = "GitHub login was denied."; return true
        case .error:
            phase = .idle; error = st.error ?? "GitHub login failed."; return true
        case .idle, .unknown:
            // The server forgot the flow (it restarted): same outcome as the console, a clear retry.
            phase = .idle; error = st.error ?? "GitHub login did not complete. Start again."; return true
        }
    }

    /// Polls every 3 s until the flow ends or the task is cancelled (the view went away).
    func runPolling() async {
        while !Task.isCancelled {
            guard case .waiting = phase else { return }
            await sleep(.seconds(3))
            if Task.isCancelled { return }
            if await pollOnce() { return }
        }
    }

    func cancel() { Self.pending = nil; if case .waiting = phase { phase = .idle } }

    func saveToken() async {
        let t = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty, !busy else { return }
        busy = true; error = nil
        token = "" // gone from the field before the request leaves
        defer { busy = false }
        do {
            let r = try await api.githubSaveToken(t)
            phase = .connected(login: r.login, warning: r.warning)
            showToken = false
            await load()
            await onConnected?()
        } catch {
            self.error = error.localizedDescription
        }
    }
}

// MARK: OAuth callback

/// What came back to the app on `bordo://oauth/callback?...`.
struct OAuthCallback: Equatable {
    var code: String?
    var state: String?
    var error: String?
    var errorDescription: String?

    static func parse(_ url: URL) -> OAuthCallback? {
        guard let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems, !items.isEmpty else { return nil }
        func v(_ k: String) -> String? { items.first { $0.name == k }?.value.flatMap { $0.isEmpty ? nil : $0 } }
        let cb = OAuthCallback(code: v("code"), state: v("state"), error: v("error"), errorDescription: v("error_description"))
        return cb.code == nil && cb.error == nil ? nil : cb
    }
}

/// Thrown by the browser step when the person closes the sign-in sheet. Not an error to show.
struct OAuthCancelled: Error {}

let oauthRedirectURI = "bordo://oauth/callback"
let oauthCallbackScheme = "bordo"

// MARK: MCP servers

/// The add-server form. Credentials live here only until the request is sent.
struct MCPDraft: Equatable {
    var name = ""
    var url = ""
    var bearerToken = ""
    var headerName = ""
    var headerValue = ""
    var clientID = ""
    var clientSecret = ""
    var autoApprove = false

    static let nameRule = #"^[a-z0-9_-]{1,32}$"#
    static let headerRule = #"^[A-Za-z0-9-]{1,64}$"#

    /// What is wrong with the form, in the order the fields appear. Empty means it can be sent.
    var problems: [String] {
        var out: [String] = []
        if name.range(of: Self.nameRule, options: .regularExpression) == nil {
            out.append("Name: 1 to 32 characters, lowercase letters, digits, - or _.")
        }
        if !Self.isAcceptableURL(url) { out.append("URL: use https:// (http:// only for localhost).") }
        if !bearerToken.isEmpty && !headerName.isEmpty { out.append("Use either a bearer token or a custom header, not both.") }
        if !headerName.isEmpty || !headerValue.isEmpty {
            if headerName.range(of: Self.headerRule, options: .regularExpression) == nil { out.append("Header name: letters, digits and - only.") }
            if headerValue.isEmpty { out.append("Header value is empty.") }
        }
        if !clientSecret.isEmpty && clientID.isEmpty { out.append("An OAuth client secret needs a client id.") }
        return out
    }

    var isValid: Bool { problems.isEmpty }

    static func isAcceptableURL(_ s: String) -> Bool {
        guard let u = URL(string: s.trimmingCharacters(in: .whitespaces)), let host = u.host, !host.isEmpty else { return false }
        if u.user != nil || u.password != nil { return false } // credentials do not belong in a URL
        switch u.scheme?.lowercased() {
        case "https": return true
        case "http": return ["localhost", "127.0.0.1", "::1"].contains(host.lowercased())
        default: return false
        }
    }

    /// The request body for `POST /integrations/mcp`.
    var body: JSON {
        var o: [String: JSON] = ["name": .string(name), "url": .string(url.trimmingCharacters(in: .whitespaces)), "auto_approve": .bool(autoApprove)]
        if !bearerToken.isEmpty {
            o["headers"] = ["Authorization": .string("Bearer " + bearerToken)]
        } else if !headerName.isEmpty {
            o["headers"] = .object([headerName: .string(headerValue)])
        }
        if !clientID.isEmpty {
            var oauth: [String: JSON] = ["client_id": .string(clientID)]
            if !clientSecret.isEmpty { oauth["client_secret"] = .string(clientSecret) }
            o["oauth"] = .object(oauth)
        }
        return .object(o)
    }

    mutating func clearCredentials() {
        bearerToken = ""; headerValue = ""; clientSecret = ""
    }
}

@MainActor
final class MCPListModel: ObservableObject {
    @Published private(set) var servers: [MCPServer] = []
    @Published private(set) var loaded = false
    @Published private(set) var working: Set<String> = []
    @Published var error: String?
    @Published var notice: String?
    @Published var draft = MCPDraft()
    @Published private(set) var adding = false

    private let api: any ConnectAPI
    /// Opens the authorization URL and returns the URL the browser was sent back to.
    private let authenticate: (URL, String) async throws -> URL

    init(api: any ConnectAPI, authenticate: @escaping (URL, String) async throws -> URL) {
        self.api = api; self.authenticate = authenticate
    }

    func load() async {
        do { servers = try await api.mcpServers(); error = nil } catch { self.error = error.localizedDescription }
        loaded = true
    }

    /// Sends the draft. The credentials are cleared the moment the request is built, whatever the
    /// outcome: a failed add means retyping the token, which beats keeping it around.
    func add() async -> Bool {
        guard draft.isValid, !adding else { return false }
        adding = true; error = nil
        let body = draft.body
        let name = draft.name
        draft.clearCredentials()
        defer { adding = false }
        do {
            let s = try await api.mcpAdd(body)
            replace(s)
            notice = s.needsSignIn ? "\(name) added. Sign in to finish." : "\(name) added."
            draft = MCPDraft()
            return true
        } catch {
            self.error = error.localizedDescription
            return false
        }
    }

    func delete(_ s: MCPServer) async {
        guard s.canDelete else { return }
        working.insert(s.name); defer { working.remove(s.name) }
        do { try await api.mcpDelete(s.name); servers.removeAll { $0.name == s.name } } catch { self.error = error.localizedDescription }
    }

    func reconnect(_ s: MCPServer) async {
        working.insert(s.name); defer { working.remove(s.name) }
        do { replace(try await api.mcpReconnect(s.name)) } catch { self.error = error.localizedDescription }
    }

    /// How a sign-in attempt ended. The catalog uses the same step, so it behaves exactly like the Sign in button.
    enum SignInOutcome: Equatable {
        case signedIn(MCPServer)
        /// The person closed the sheet: nothing to report.
        case cancelled
        case failed(String)
    }

    /// The whole OAuth round trip for one server: start, browser, state check, complete. It updates the
    /// list on success and touches nothing else, so each caller decides how to report the outcome.
    func performSignIn(_ s: MCPServer) async -> SignInOutcome {
        working.insert(s.name); defer { working.remove(s.name) }
        do {
            let start = try await api.mcpOAuthStart(name: s.name, redirectURI: oauthRedirectURI)
            guard let url = start.authorizationURL, url.scheme?.lowercased() == "https" else {
                throw AgentError(status: 0, message: "The server did not give a valid sign-in address.")
            }
            let back = try await authenticate(url, oauthCallbackScheme)
            guard let cb = OAuthCallback.parse(back) else {
                throw AgentError(status: 0, message: "The sign-in page returned nothing the app could read.")
            }
            // The state ties this answer to the request we made.
            guard let st = cb.state, st == start.state else {
                throw AgentError(status: 0, message: "The sign-in response did not match the request. Try again.")
            }
            let done = try await api.mcpOAuthComplete(state: st, code: cb.code, error: cb.error, errorDescription: cb.errorDescription)
            replace(done)
            return .signedIn(done)
        } catch is OAuthCancelled {
            return .cancelled
        } catch {
            return .failed(error.localizedDescription)
        }
    }

    func signIn(_ s: MCPServer) async {
        error = nil
        switch await performSignIn(s) {
        case .signedIn: notice = "\(s.name) is signed in."
        case .cancelled: break
        case .failed(let message): error = message
        }
    }

    /// Puts a server the agent just returned into the list (replacing the one with the same name).
    func apply(_ s: MCPServer) { replace(s) }

    private func replace(_ s: MCPServer) {
        if let i = servers.firstIndex(where: { $0.name == s.name }) { servers[i] = s } else { servers.append(s) }
        servers.sort { $0.name < $1.name }
    }
}

// MARK: Secrets and services

@MainActor
final class ServicesModel: ObservableObject {
    @Published private(set) var secrets: OpsSecrets?
    @Published private(set) var status: OpsStatus?
    @Published private(set) var restarting: Set<String> = []
    @Published var error: String?
    @Published var notice: String?

    private let api: any ConnectAPI
    private let sleep: Sleeper
    /// Called when the agent itself was restarted, so the app can re-check its tunnel.
    private let afterAgentRestart: () async -> Void
    private let maxWaitSeconds: Int

    init(api: any ConnectAPI, sleep: @escaping Sleeper = realSleep, maxWaitSeconds: Int = 90,
         afterAgentRestart: @escaping () async -> Void = {}) {
        self.api = api; self.sleep = sleep; self.maxWaitSeconds = maxWaitSeconds; self.afterAgentRestart = afterAgentRestart
    }

    func load() async {
        async let s = try? await api.opsSecrets()
        async let o = try? await api.opsStatus()
        let (sec, st) = await (s, o)
        if let sec { secrets = sec }
        if let st { status = st }
        error = (sec == nil && st == nil && secrets == nil && status == nil) ? "Could not read the server's status." : nil
    }

    func restart(_ service: String) async {
        guard status?.canRestart(service) == true, !restarting.contains(service) else { return }
        error = nil
        do { try await api.opsRestart([service]) } catch {
            self.error = error.localizedDescription
            return
        }
        restarting.insert(service)
        notice = service == "bordo-agent" ? "Restarting the agent. The app reconnects by itself." : "Restarting \(service)."
        await waitUntilBack(service)
        restarting.remove(service)
        if service == "bordo-agent" { await afterAgentRestart() }
        await load()
    }

    /// Waits for the service to answer again. The agent's own restart drops the app's requests for a
    /// moment, so errors while waiting are expected and ignored.
    private func waitUntilBack(_ service: String) async {
        var waited = 0
        var sawDown = service != "bordo-agent" && service != "bordod" // those two cut the status call itself off
        await sleep(.seconds(2)); waited += 2
        while waited < maxWaitSeconds {
            if let st = try? await api.opsStatus() {
                let state = st.services.first { $0.name == service }?.state ?? ""
                let running = state.isEmpty || state == "running"
                if running && (sawDown || waited >= 6) { status = st; notice = "\(service) is back."; return }
            } else {
                sawDown = true
            }
            await sleep(.seconds(2)); waited += 2
        }
        notice = "\(service) did not report back within \(maxWaitSeconds) seconds. Check it on the server."
    }
}

import Foundation

struct AgentError: LocalizedError {
    let status: Int
    let message: String
    var errorDescription: String? { message }

    /// What to say when the answer carries no message of its own. A 502, 503 or 504 comes from the
    /// tunnel in front of the agent, most often because the agent is restarting (an update, a restart).
    static func fallback(_ status: Int) -> String {
        switch status {
        case 502, 503, 504: return "The server is not answering right now. It may be restarting. Try again in a moment."
        default: return "Request failed (\(status))"
        }
    }
}

/// REST client for the agent (and, through its `/v1` passthrough, the control plane).
/// Traffic goes either to the loopback end of the SSH tunnel or, for an agent published behind
/// Cloudflare Access, straight to its https address with the Access service-token headers.
final class AgentClient: @unchecked Sendable {
    let token: String
    /// Extra headers for every request (the Cloudflare Access service token). Empty over the tunnel.
    let extraHeaders: [String: String]
    private let session: URLSession
    private let lock = NSLock()
    private var _baseURL: URL

    /// The loopback end of the tunnel. It changes when the tunnel is rebuilt after the phone slept,
    /// so everything holding this client keeps working without being recreated.
    var baseURL: URL {
        lock.lock(); defer { lock.unlock() }
        return _baseURL
    }

    /// Point the client at a new tunnel port.
    func retarget(port: UInt16) {
        lock.lock(); defer { lock.unlock() }
        _baseURL = URL(string: "http://127.0.0.1:\(port)")!
    }

    convenience init(port: UInt16, token: String) {
        self.init(baseURL: URL(string: "http://127.0.0.1:\(port)")!, token: token)
    }

    init(baseURL: URL, token: String, extraHeaders: [String: String] = [:]) {
        _baseURL = baseURL
        self.token = token
        self.extraHeaders = extraHeaders
        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 30
        cfg.waitsForConnectivity = false
        if Self.isLoopback(baseURL) { cfg.connectionProxyDictionary = [:] } // never route loopback through a system proxy
        session = URLSession(configuration: cfg)
    }

    static func isLoopback(_ url: URL) -> Bool {
        ["127.0.0.1", "localhost", "::1"].contains((url.host ?? "").lowercased())
    }

    /// Headers every request to this agent carries: the agent token and any Cloudflare Access token.
    func authHeaders() -> [String: String] {
        var h = extraHeaders
        if !token.isEmpty { h["Authorization"] = "Bearer \(token)" }
        return h
    }

    /// Authenticated request. `path` may include a query string.
    func request(_ path: String, method: String = "GET", body: JSON? = nil) -> URLRequest {
        var r = URLRequest(url: URL(string: baseURL.absoluteString + path)!)
        r.httpMethod = method
        for (k, v) in authHeaders() { r.setValue(v, forHTTPHeaderField: k) }
        if let body {
            r.setValue("application/json", forHTTPHeaderField: "Content-Type")
            r.httpBody = try? JSONEncoder().encode(body)
        }
        return r
    }

    @discardableResult
    func send(_ path: String, method: String = "GET", body: JSON? = nil, fresh: Bool = false) async throws -> JSON {
        let (data, resp): (Data, URLResponse)
        do {
            if fresh {
                // Own cache-less session for this one call, so a connection that died with a restarting agent is never reused.
                let cfg = URLSessionConfiguration.ephemeral
                cfg.timeoutIntervalForRequest = 35
                cfg.waitsForConnectivity = false
                cfg.requestCachePolicy = .reloadIgnoringLocalCacheData
                if Self.isLoopback(baseURL) { cfg.connectionProxyDictionary = [:] }
                let s = URLSession(configuration: cfg)
                defer { s.finishTasksAndInvalidate() }
                (data, resp) = try await s.data(for: request(path, method: method, body: body))
            } else {
                (data, resp) = try await session.data(for: request(path, method: method, body: body))
            }
        } catch let e as URLError where e.code == .cancelled {
            throw e
        } catch {
            throw AgentError(status: 0, message: Self.isLoopback(baseURL) ? "Can't reach the agent through the tunnel." : "Can't reach the agent at \(baseURL.host ?? "its address"). Check the address and the network.")
        }
        let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
        let json = JSON.parse(data) ?? .null
        if status == 403, !Self.isLoopback(baseURL), json["error"].string == nil {
            // Cloudflare Access answers with its own page, not the agent's JSON.
            throw AgentError(status: 403, message: "Cloudflare Access refused the app. Check the Access client ID and secret for this server.")
        }
        guard (200..<300).contains(status) else {
            let msg = json["error"].string ?? (status == 401 ? "The agent rejected the agent token. Compare it with BORDO_AGENT_TOKEN in the server's deploy .env." : AgentError.fallback(status))
            throw AgentError(status: status, message: msg)
        }
        return json
    }

    /// A picture attached to a message in a stored chat.
    func chatImage(chat: String, name: String) async throws -> Data {
        let (data, resp) = try await session.data(for: request("/chats/\(chat)/images/\(name)"))
        guard (resp as? HTTPURLResponse)?.statusCode == 200 else { throw AgentError(status: (resp as? HTTPURLResponse)?.statusCode ?? 0, message: "The picture is no longer on the server.") }
        return data
    }

    // MARK: Chats

    func listChats() async throws -> [ChatSession] {
        try await send("/chats")["chats"].array.map(ChatSession.init)
    }

    /// The slash commands this agent understands. An older agent has none.
    func commands() async -> [SlashCommand] {
        ((try? await send("/commands")["commands"].array) ?? []).map(SlashCommand.init).filter { !$0.name.isEmpty }
    }

    func createChat() async throws -> ChatSession {
        ChatSession(json: try await send("/chats", method: "POST", body: [:]))
    }

    func deleteChat(_ id: String) async throws { try await send("/chats/\(id)", method: "DELETE") }

    func renameChat(_ id: String, title: String) async throws {
        try await send("/chats/\(id)/title", method: "PUT", body: ["title": .string(title)])
    }

    /// Drop the chat's n-th user message (0-based) and everything after it, ahead of a retry or edit.
    func truncateChat(_ id: String, userIndex: Int) async throws {
        try await send("/chats/\(id)/truncate", method: "POST", body: ["user_index": .number(Double(userIndex))])
    }

    /// New chat holding everything before the n-th user message of `id`.
    func forkChat(_ id: String, userIndex: Int) async throws -> ChatSession {
        ChatSession(json: try await send("/chats/\(id)/fork", method: "POST", body: ["user_index": .number(Double(userIndex))]))
    }

    func decide(approval id: String, approve: Bool) async throws {
        try await send("/approvals/\(id)/\(approve ? "approve" : "reject")", method: "POST")
    }

    // MARK: Control plane (via the agent's /v1 passthrough)

    func cp(_ path: String, method: String = "GET", body: JSON? = nil) async throws -> JSON {
        try await send("/v1" + path, method: method, body: body)
    }

    func projects() async throws -> [Project] {
        try await cp("/projects?include=release_status")["projects"].array.map(Project.init)
    }

    func regions() async throws -> [Region] { try await cp("/regions")["regions"].array.map(Region.init) }

    func nodes(region: String) async throws -> [NodeHealth] {
        let enc = region.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? region
        return try await cp("/regions/\(enc)/health")["nodes"].array.map(NodeHealth.init)
    }

    func releases(project: String) async throws -> [Release] {
        try await cp("/releases?project_id=\(project)")["releases"].array.map(Release.init)
    }

    func builds(project: String) async throws -> [Build] {
        try await cp("/builds?project_id=\(project)")["builds"].array.map(Build.init)
    }

    func templates() async throws -> [Template] { try await cp("/templates")["templates"].array.map(Template.init) }
}

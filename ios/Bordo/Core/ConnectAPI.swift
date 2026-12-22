import Foundation

/// Why adding a catalog entry failed. `code` is the machine-readable reason the agent may send next to
/// its message; the app acts on it (`github_not_connected` starts the GitHub login) and shows `message`.
struct CatalogAddError: LocalizedError, Equatable {
    let status: Int
    let message: String
    let code: String?
    var errorDescription: String? { message }

    static let gitHubNotConnected = "github_not_connected"
    var isGitHubNotConnected: Bool { code == Self.gitHubNotConnected }

    /// Builds the error from the agent's answer. Pure, so a test can feed it a 409 body.
    static func from(status: Int, json: JSON) -> CatalogAddError {
        let message = json["error"].string ?? (status == 401 ? "The agent rejected the agent token." : "Request failed (\(status))")
        return CatalogAddError(status: status, message: message, code: json["code"].string.flatMap { $0.isEmpty ? nil : $0 })
    }
}

/// What the Connect screens need from the agent. `AgentClient` implements it; tests use a fake.
protocol ConnectAPI: UpdateAPI {
    func githubStatus() async throws -> GitHubStatus
    func githubDeviceStart() async throws -> DeviceStart
    func githubDeviceStatus() async throws -> DeviceStatus
    /// Saves a personal access token. The token is only sent, never kept.
    func githubSaveToken(_ token: String) async throws -> (login: String?, warning: String?)

    func mcpServers() async throws -> [MCPServer]
    /// The curated list of servers that can be connected without typing an address.
    func mcpCatalog() async throws -> [CatalogEntry]
    /// Adds a catalog entry by id. `token` is only for entries that sign in with one; it is sent, never kept.
    func mcpAddFromCatalog(id: String, token: String?) async throws -> MCPServer
    func mcpAdd(_ body: JSON) async throws -> MCPServer
    func mcpDelete(_ name: String) async throws
    func mcpReconnect(_ name: String) async throws -> MCPServer
    func mcpOAuthStart(name: String, redirectURI: String) async throws -> OAuthStart
    func mcpOAuthComplete(state: String, code: String?, error: String?, errorDescription: String?) async throws -> MCPServer

    func opsSecrets() async throws -> OpsSecrets
    func opsStatus() async throws -> OpsStatus
    func opsRestart(_ services: [String]) async throws
}

extension AgentClient {
    // MARK: Updates (through the agent, which forwards to the supervisor)

    func updateStatus() async throws -> UpdateStatus {
        // A fresh connection every time: the agent restarts during an update and a pooled one would be dead.
        UpdateStatus(json: try await send("/ops/update/status", fresh: true))
    }

    func updateApply(version: String?) async throws {
        let body: JSON = version.map { ["version": .string($0)] } ?? [:]
        try await send("/ops/update/apply", method: "POST", body: body, fresh: true)
    }

    func updateRollback() async throws {
        try await send("/ops/update/rollback", method: "POST", body: [:], fresh: true)
    }
}

extension AgentClient: ConnectAPI {
    private func pathName(_ name: String) -> String {
        name.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? name
    }

    // MARK: GitHub (existing control-plane routes, through the agent's /v1 passthrough)

    func githubStatus() async throws -> GitHubStatus {
        async let setup = cp("/setup/status")
        // The second call only adds the login; losing it must not hide the connection state.
        async let gh = (try? await cp("/github/status")) ?? .null
        return GitHubStatus(setup: try await setup, github: await gh)
    }

    func githubDeviceStart() async throws -> DeviceStart {
        // The control plane refuses anything but a JSON body here.
        DeviceStart(json: try await cp("/github/device/start", method: "POST", body: [:]))
    }

    func githubDeviceStatus() async throws -> DeviceStatus {
        DeviceStatus(json: try await cp("/github/device/status"))
    }

    func githubSaveToken(_ token: String) async throws -> (login: String?, warning: String?) {
        let r = try await cp("/github/user-token", method: "POST", body: ["token": .string(token)])
        return (r["login"].string.flatMap { $0.isEmpty ? nil : $0 }, r["warning"].string.flatMap { $0.isEmpty ? nil : $0 })
    }

    // MARK: MCP servers

    func mcpServers() async throws -> [MCPServer] {
        try await send("/integrations/mcp")["servers"].array.map(MCPServer.init)
    }

    func mcpCatalog() async throws -> [CatalogEntry] {
        try await send("/integrations/catalog")["entries"].array.compactMap(CatalogEntry.init(json:))
    }

    /// Own session, because `send` keeps only an error's message and this call needs its `code` too.
    /// Same settings as the agent client: loopback only, never through a system proxy.
    private static let catalogSession: URLSession = {
        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 30
        cfg.waitsForConnectivity = false
        cfg.connectionProxyDictionary = [:]
        return URLSession(configuration: cfg)
    }()

    func mcpAddFromCatalog(id: String, token: String?) async throws -> MCPServer {
        var body: [String: JSON] = ["id": .string(id)]
        if let token, !token.isEmpty { body["token"] = .string(token) }
        let (data, resp): (Data, URLResponse)
        do {
            (data, resp) = try await Self.catalogSession.data(for: request("/integrations/mcp/catalog", method: "POST", body: .object(body)))
        } catch let e as URLError where e.code == .cancelled {
            throw e
        } catch {
            throw AgentError(status: 0, message: "Can't reach the agent through the tunnel.")
        }
        let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
        let json = JSON.parse(data) ?? .null
        guard (200..<300).contains(status) else { throw CatalogAddError.from(status: status, json: json) }
        return MCPServer(json: json)
    }

    func mcpAdd(_ body: JSON) async throws -> MCPServer {
        MCPServer(json: try await send("/integrations/mcp", method: "POST", body: body))
    }

    func mcpDelete(_ name: String) async throws {
        try await send("/integrations/mcp/\(pathName(name))", method: "DELETE")
    }

    func mcpReconnect(_ name: String) async throws -> MCPServer {
        MCPServer(json: try await send("/integrations/mcp/\(pathName(name))/reconnect", method: "POST", body: [:]))
    }

    func mcpOAuthStart(name: String, redirectURI: String) async throws -> OAuthStart {
        OAuthStart(json: try await send("/integrations/mcp/\(pathName(name))/oauth/start", method: "POST",
                                        body: ["redirect_uri": .string(redirectURI)]))
    }

    func mcpOAuthComplete(state: String, code: String?, error: String?, errorDescription: String?) async throws -> MCPServer {
        var body: [String: JSON] = ["state": .string(state)]
        if let code { body["code"] = .string(code) }
        if let error { body["error"] = .string(error) }
        if let errorDescription { body["error_description"] = .string(errorDescription) }
        return MCPServer(json: try await send("/integrations/mcp/oauth/complete", method: "POST", body: .object(body)))
    }

    // MARK: Secrets and services

    func opsSecrets() async throws -> OpsSecrets { OpsSecrets(json: try await send("/ops/secrets")) }
    func opsStatus() async throws -> OpsStatus { OpsStatus(json: try await send("/ops/status")) }

    func opsRestart(_ services: [String]) async throws {
        try await send("/ops/restart", method: "POST", body: ["services": .array(services.map { .string($0) })])
    }
}

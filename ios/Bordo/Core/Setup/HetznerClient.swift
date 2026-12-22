import Foundation

/// A Hetzner Cloud failure, mapped to something a person can act on. Never carries the token.
enum HetznerError: Error, Equatable, LocalizedError {
    case invalidToken
    case forbidden
    case resourceLimit(String)
    case locked
    /// This server type cannot be placed in this location right now: try the next one.
    case unavailable(String)
    case nameTaken
    case inUse
    case rateLimited
    case notFound
    case invalidLabel(String)
    case api(status: Int, code: String, message: String)
    case malformedResponse

    var errorDescription: String? {
        switch self {
        case .invalidToken: return "Hetzner did not accept this token. Check that you copied the whole token and that it has Read & Write access."
        case .forbidden: return "This Hetzner token is not allowed to do that. Create a token with Read & Write access."
        case .resourceLimit(let m): return "Your Hetzner project has reached a limit (\(m)). Delete something there or ask Hetzner to raise the limit."
        case .locked: return "Hetzner is still busy with this resource. Try again in a moment."
        case .unavailable: return "Hetzner has no capacity for this server size here right now."
        case .nameTaken: return "A Hetzner resource with this name already exists."
        case .inUse: return "The Hetzner resource is still in use."
        case .rateLimited: return "Hetzner is rate limiting requests. Wait a minute and try again."
        case .notFound: return "Hetzner could not find that resource."
        case .invalidLabel(let v): return "\"\(v)\" cannot be used as a Hetzner label (63 characters at most)."
        case .api(let s, _, let m): return "Hetzner said: \(m) (HTTP \(s))."
        case .malformedResponse: return "Hetzner sent a reply the app could not read."
        }
    }

    /// Worth trying again later without changing anything.
    var isTransient: Bool {
        switch self {
        case .locked, .rateLimited, .inUse: return true
        case .api(let s, _, _): return s >= 500
        default: return false
        }
    }
}

struct HetznerServer: Equatable, Sendable {
    var id: Int64
    var name: String
    var status: String
    var ipv4: String?
    var labels: [String: String]
}

struct HetznerFirewall: Equatable, Sendable {
    var id: Int64
    var name: String
    var labels: [String: String]
}

struct HetznerServerSpec: Equatable, Sendable {
    var name: String
    var serverType = HetznerClient.defaultServerType
    var image = HetznerClient.defaultImage
    var location = HetznerClient.defaultLocation
    var userData: String
    var firewallID: Int64
    var labels: [String: String]
}

/// The few Hetzner Cloud calls provisioning needs. Never logs, and never puts the token in an error.
struct HetznerClient: Sendable {
    static let baseURL = "https://api.hetzner.cloud/v1"
    static let defaultServerType = "cx23"
    static let defaultImage = "ubuntu-24.04"
    static let defaultLocation = "fsn1"
    /// Tried in order when a location has no capacity.
    static let fallbackLocations = ["fsn1", "nbg1", "hel1"]
    static let managedByKey = "managed-by"
    static let managedByValue = "bordo-app"
    /// Set by the agent on machines it adds for apps; the value is the parent server's label.
    static let parentKey = "bordo-parent"
    static let ownerKey = "bordo-owner"
    static let ownerValue = "app"
    static let maxLabelValue = 63

    var transport: HTTPTransport
    private let token: String

    init(transport: HTTPTransport = URLSessionTransport(), token: String) {
        self.transport = transport
        self.token = token
    }

    // MARK: Labels

    /// Labels both resources carry so only what the app made is ever deleted by it.
    static func ownLabels(serverName: String) -> [String: String] {
        [managedByKey: managedByValue, ownerKey: ownerValue, "bordo-server": serverName]
    }

    static func isValidLabelValue(_ v: String) -> Bool {
        guard !v.isEmpty, v.count <= maxLabelValue else { return false }
        return v.range(of: "^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$", options: .regularExpression) != nil
    }

    static func firewallName(for server: String) -> String { server + "-fw" }

    // MARK: Plumbing

    private func call(_ method: String, _ path: String, query: [String: String] = [:], body: [String: Any]? = nil) async throws -> Data {
        var c = URLComponents(string: Self.baseURL + path)!
        if !query.isEmpty { c.queryItems = query.sorted { $0.key < $1.key }.map { URLQueryItem(name: $0.key, value: $0.value) } }
        var headers = ["Authorization": "Bearer \(token)", "Accept": "application/json"]
        var data: Data?
        if let body {
            headers["Content-Type"] = "application/json"
            data = try JSONSerialization.data(withJSONObject: body, options: [.sortedKeys, .withoutEscapingSlashes])
        }
        let resp = try await transport.send(HTTPRequest(url: c.url!, method: method, headers: headers, body: data))
        guard (200..<300).contains(resp.status) else { throw Self.error(status: resp.status, body: resp.body) }
        return resp.body
    }

    static func error(status: Int, body: Data) -> HetznerError {
        struct E: Decodable { struct Inner: Decodable { var code: String?; var message: String? }; var error: Inner? }
        let e = try? JSONDecoder().decode(E.self, from: body)
        let code = e?.error?.code ?? ""
        let message = e?.error?.message ?? HTTPURLResponse.localizedString(forStatusCode: status)
        switch (status, code) {
        // Specific codes first: a limit error arrives as HTTP 403 too.
        case (_, "resource_limit_exceeded"), (_, "limit_reached"): return .resourceLimit(message)
        case (_, "locked"): return .locked
        case (_, "resource_unavailable"), (_, "placement_error"), (_, "server_type_unavailable"): return .unavailable(message)
        case (_, "uniqueness_error"): return .nameTaken
        case (_, "resource_in_use"): return .inUse
        case (_, "rate_limit_exceeded"), (429, _): return .rateLimited
        case (401, _), (_, "unauthorized"): return .invalidToken
        case (403, _), (_, "forbidden"): return .forbidden
        case (404, _), (_, "not_found"): return .notFound
        default: return .api(status: status, code: code, message: message)
        }
    }

    // MARK: Decoding

    private struct ServerDTO: Decodable {
        struct Net: Decodable { struct V4: Decodable { var ip: String? }; var ipv4: V4? }
        var id: Int64
        var name: String
        var status: String
        var labels: [String: String]?
        var public_net: Net?
        var model: HetznerServer {
            HetznerServer(id: id, name: name, status: status, ipv4: public_net?.ipv4?.ip, labels: labels ?? [:])
        }
    }
    private struct FirewallDTO: Decodable {
        var id: Int64
        var name: String
        var labels: [String: String]?
        var model: HetznerFirewall { HetznerFirewall(id: id, name: name, labels: labels ?? [:]) }
    }
    private struct Paged: Decodable {
        struct Meta: Decodable { struct P: Decodable { var next_page: Int? }; var pagination: P? }
        var meta: Meta?
        var nextPage: Int? { meta?.pagination?.next_page }
    }
    private func decode<T: Decodable>(_ d: Data, _ t: T.Type) throws -> T {
        guard let v = try? JSONDecoder().decode(T.self, from: d) else { throw HetznerError.malformedResponse }
        return v
    }

    // MARK: Endpoints

    /// Cheap authenticated read: a bad token fails here, before anything is created.
    func validateToken() async throws {
        _ = try await call("GET", "/servers", query: ["per_page": "1"])
    }

    func findServer(name: String) async throws -> HetznerServer? {
        struct R: Decodable { var servers: [ServerDTO] }
        let r = try decode(try await call("GET", "/servers", query: ["name": name]), R.self)
        return r.servers.first?.model
    }

    /// nil when the server is gone.
    func getServer(id: Int64) async throws -> HetznerServer? {
        struct R: Decodable { var server: ServerDTO }
        do {
            return try decode(try await call("GET", "/servers/\(id)"), R.self).server.model
        } catch HetznerError.notFound { return nil }
    }

    func createServer(_ spec: HetznerServerSpec) async throws -> HetznerServer {
        for v in spec.labels.values where !Self.isValidLabelValue(v) { throw HetznerError.invalidLabel(v) }
        struct R: Decodable { var server: ServerDTO }
        let body: [String: Any] = [
            "name": spec.name,
            "server_type": spec.serverType,
            "image": spec.image,
            "location": spec.location,
            "public_net": ["enable_ipv4": true, "enable_ipv6": true],
            "firewalls": [["firewall": spec.firewallID]],
            "user_data": spec.userData,
            "labels": spec.labels,
            "start_after_create": true,
        ]
        return try decode(try await call("POST", "/servers", body: body), R.self).server.model
    }

    /// Succeeds when the server is already gone.
    func deleteServer(id: Int64) async throws {
        do { _ = try await call("DELETE", "/servers/\(id)") } catch HetznerError.notFound {}
    }

    func findFirewall(name: String) async throws -> HetznerFirewall? {
        struct R: Decodable { var firewalls: [FirewallDTO] }
        let r = try decode(try await call("GET", "/firewalls", query: ["name": name]), R.self)
        return r.firewalls.first?.model
    }

    /// No rules at all: Hetzner then drops every inbound packet, which is what we want (the agent
    /// is reached through an outbound tunnel).
    func createFirewall(name: String, labels: [String: String]) async throws -> HetznerFirewall {
        for v in labels.values where !Self.isValidLabelValue(v) { throw HetznerError.invalidLabel(v) }
        struct R: Decodable { var firewall: FirewallDTO }
        let body: [String: Any] = ["name": name, "rules": [Any](), "labels": labels]
        return try decode(try await call("POST", "/firewalls", body: body), R.self).firewall.model
    }

    /// Succeeds when the firewall is already gone. `.inUse` / `.locked` mean it is still attached.
    func deleteFirewall(id: Int64) async throws {
        do { _ = try await call("DELETE", "/firewalls/\(id)") } catch HetznerError.notFound {}
    }

    // MARK: Machines added by the agent

    /// The label selector that matches only machines the agent added for this parent server.
    static func childSelector(parent: String) -> String { "\(managedByKey)=\(managedByValue),\(parentKey)=\(parent)" }

    /// True only when a resource carries both labels for this parent. Checked again on every item a
    /// selector query returns, so nothing without them can ever be deleted, whatever the API says.
    static func isChild(_ labels: [String: String], of parent: String) -> Bool {
        labels[managedByKey] == managedByValue && labels[parentKey] == parent
    }

    func listServers(labelSelector: String) async throws -> [HetznerServer] {
        struct R: Decodable { var servers: [ServerDTO] }
        var out: [HetznerServer] = []
        var page = 1
        while page <= 20 {
            let data = try await call("GET", "/servers", query: ["label_selector": labelSelector, "per_page": "50", "page": String(page)])
            out += try decode(data, R.self).servers.map(\.model)
            guard let next = (try? decode(data, Paged.self))?.nextPage, next > page else { break }
            page = next
        }
        return out
    }

    func listFirewalls(labelSelector: String) async throws -> [HetznerFirewall] {
        struct R: Decodable { var firewalls: [FirewallDTO] }
        var out: [HetznerFirewall] = []
        var page = 1
        while page <= 20 {
            let data = try await call("GET", "/firewalls", query: ["label_selector": labelSelector, "per_page": "50", "page": String(page)])
            out += try decode(data, R.self).firewalls.map(\.model)
            guard let next = (try? decode(data, Paged.self))?.nextPage, next > page else { break }
            page = next
        }
        return out
    }
}

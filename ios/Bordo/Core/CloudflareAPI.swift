import Foundation

enum CloudflareAPIError: Error, Equatable {
    /// POST /user/tokens refused: the user left `user-api-tokens.write` off the consent screen.
    case sensitiveScopeMissing
    case unauthorized
    case api(status: Int, messages: [String])
    case malformedResponse
    /// A DNS record with this name exists and was not created by Bordo; we never overwrite it.
    case dnsRecordNotOwned(name: String)
}

struct CloudflareZone: Decodable, Equatable, Sendable {
    struct Account: Decodable, Equatable, Sendable { var id: String; var name: String? }
    var id: String
    var name: String
    var account: Account?
}

struct CloudflareTunnel: Decodable, Equatable, Sendable {
    var id: String
    var name: String
}

struct CloudflareIngressRule: Equatable, Sendable {
    var hostname: String?
    var service: String
}

struct CloudflareMintedToken: Equatable, CustomStringConvertible, CustomDebugStringConvertible, Sendable {
    var id: String
    var value: String
    var description: String { "CloudflareMintedToken(<redacted>)" }
    var debugDescription: String { description }
}

struct CloudflareEnsuredTunnel: Equatable, CustomStringConvertible, CustomDebugStringConvertible, Sendable {
    var tunnelID: String
    var connectorToken: String
    var created: Bool
    var description: String { "CloudflareEnsuredTunnel(\(tunnelID), <redacted>)" }
    var debugDescription: String { description }
}

/// Just what phone-side setup needs from the Cloudflare v4 API.
struct CloudflareAPI: Sendable {
    static let baseURL = "https://api.cloudflare.com/client/v4"
    static let dnsWriteGroup = "4755a26eedb94da69e1066d98aa820be"
    static let zoneReadGroup = "c8fed203ed3043cba015a93ad1616f1f"
    /// Marks DNS records Bordo created, so an upsert never clobbers someone else's record.
    static let ownerComment = "managed by bordo"

    var transport: HTTPTransport
    var accessToken: @Sendable () async throws -> String

    init(transport: HTTPTransport = URLSessionTransport(), accessToken: @escaping @Sendable () async throws -> String) {
        self.transport = transport
        self.accessToken = accessToken
    }

    // MARK: Envelope plumbing

    private struct Envelope<T: Decodable>: Decodable {
        struct E: Decodable { var code: Int?; var message: String? }
        var success: Bool
        var errors: [E]?
        var result: T?
    }
    private struct Empty: Decodable {}

    private func call<T: Decodable>(_ method: String, _ path: String, query: [String: String] = [:],
                                    body: [String: Any]? = nil, as: T.Type = T.self) async throws -> T {
        var c = URLComponents(string: Self.baseURL + path)!
        if !query.isEmpty { c.queryItems = query.sorted { $0.key < $1.key }.map { URLQueryItem(name: $0.key, value: $0.value) } }
        var headers = ["Authorization": "Bearer \(try await accessToken())", "Accept": "application/json"]
        var data: Data?
        if let body {
            headers["Content-Type"] = "application/json"
            data = try JSONSerialization.data(withJSONObject: body, options: [.sortedKeys])
        }
        let resp = try await transport.send(HTTPRequest(url: c.url!, method: method, headers: headers, body: data))
        if resp.status == 401 { throw CloudflareAPIError.unauthorized }
        let env = try? JSONDecoder().decode(Envelope<T>.self, from: resp.body)
        guard (200..<300).contains(resp.status), let env, env.success else {
            throw CloudflareAPIError.api(status: resp.status, messages: (env?.errors ?? []).compactMap(\.message))
        }
        if let r = env.result { return r }
        if T.self == Empty.self { return Empty() as! T }
        throw CloudflareAPIError.malformedResponse
    }

    // MARK: Endpoints

    func listZones() async throws -> [CloudflareZone] {
        try await call("GET", "/zones", query: ["per_page": "50", "status": "active"])
    }

    func findTunnel(accountID: String, name: String) async throws -> CloudflareTunnel? {
        let all: [CloudflareTunnel] = try await call("GET", "/accounts/\(accountID)/cfd_tunnel",
                                                     query: ["name": name, "is_deleted": "false"])
        return all.first { $0.name == name }
    }

    func createTunnel(accountID: String, name: String) async throws -> CloudflareTunnel {
        try await call("POST", "/accounts/\(accountID)/cfd_tunnel", body: ["name": name, "config_src": "cloudflare"])
    }

    func putTunnelIngress(accountID: String, tunnelID: String, rules: [CloudflareIngressRule]) async throws {
        var ingress: [[String: String]] = rules.map { r in
            var d = ["service": r.service]
            if let h = r.hostname { d["hostname"] = h }
            return d
        }
        ingress.append(["service": "http_status:404"])  // required catch-all
        let _: Empty = try await call("PUT", "/accounts/\(accountID)/cfd_tunnel/\(tunnelID)/configurations",
                                      body: ["config": ["ingress": ingress]])
    }

    func tunnelToken(accountID: String, tunnelID: String) async throws -> String {
        try await call("GET", "/accounts/\(accountID)/cfd_tunnel/\(tunnelID)/token")
    }

    func deleteTunnel(accountID: String, tunnelID: String) async throws {
        let _: Empty = try await call("DELETE", "/accounts/\(accountID)/cfd_tunnel/\(tunnelID)")
    }

    private struct DNSRecord: Decodable { var id: String; var type: String; var content: String?; var comment: String? }

    /// Proxied CNAME `name` -> `<tunnelID>.cfargotunnel.com`. Updates only a record we own
    /// (our comment marker, or already pointing at this tunnel); anything else throws.
    func upsertCNAME(zoneID: String, name: String, tunnelID: String) async throws {
        let target = "\(tunnelID).cfargotunnel.com"
        let existing: [DNSRecord] = try await call("GET", "/zones/\(zoneID)/dns_records", query: ["name": name])
        let payload: [String: Any] = ["type": "CNAME", "name": name, "content": target,
                                      "proxied": true, "ttl": 1, "comment": Self.ownerComment]
        if let rec = existing.first {
            guard rec.type == "CNAME", rec.comment == Self.ownerComment || rec.content == target else {
                throw CloudflareAPIError.dnsRecordNotOwned(name: name)
            }
            let _: Empty = try await call("PUT", "/zones/\(zoneID)/dns_records/\(rec.id)", body: payload)
        } else {
            let _: Empty = try await call("POST", "/zones/\(zoneID)/dns_records", body: payload)
        }
    }

    /// Narrow user token: DNS Write + Zone Read on one zone. Needs the sensitive scope.
    func mintDNSToken(name: String, zoneID: String) async throws -> CloudflareMintedToken {
        struct R: Decodable { var id: String; var value: String }
        let body: [String: Any] = [
            "name": name,
            "policies": [[
                "effect": "allow",
                "resources": ["com.cloudflare.api.account.zone.\(zoneID)": "*"],
                "permission_groups": [["id": Self.dnsWriteGroup], ["id": Self.zoneReadGroup]],
            ]],
        ]
        do {
            let r: R = try await call("POST", "/user/tokens", body: body)
            return CloudflareMintedToken(id: r.id, value: r.value)
        } catch CloudflareAPIError.api(let status, _) where status == 403 {
            throw CloudflareAPIError.sensitiveScopeMissing
        }
    }

    /// Idempotent: reuses a same-name tunnel, rewrites its ingress, upserts the CNAME, fetches the
    /// connector token. If a later step fails, a tunnel created by this call is deleted again.
    func ensureTunnel(accountID: String, zoneID: String, name: String,
                      hostname: String, service: String) async throws -> CloudflareEnsuredTunnel {
        var created = false
        let tunnel: CloudflareTunnel
        if let existing = try await findTunnel(accountID: accountID, name: name) {
            tunnel = existing
        } else {
            tunnel = try await createTunnel(accountID: accountID, name: name)
            created = true
        }
        do {
            try await putTunnelIngress(accountID: accountID, tunnelID: tunnel.id,
                                       rules: [CloudflareIngressRule(hostname: hostname, service: service)])
            try await upsertCNAME(zoneID: zoneID, name: hostname, tunnelID: tunnel.id)
            let token = try await tunnelToken(accountID: accountID, tunnelID: tunnel.id)
            return CloudflareEnsuredTunnel(tunnelID: tunnel.id, connectorToken: token, created: created)
        } catch {
            if created { try? await deleteTunnel(accountID: accountID, tunnelID: tunnel.id) }
            throw error
        }
    }
}

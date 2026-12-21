import XCTest
@testable import Bordo

/// A fake Cloudflare + Hetzner + agent, behind one transport, with a virtual clock. Nothing here
/// touches the network.
final class FakeCloud: HTTPTransport, @unchecked Sendable {
    private let lock = NSLock()

    // virtual time
    private var clock = Date(timeIntervalSince1970: 1_700_000_000)
    var now: Date { lock.lock(); defer { lock.unlock() }; return clock }
    func advance(_ s: TimeInterval) { lock.lock(); clock = clock.addingTimeInterval(s); lock.unlock() }

    // knobs
    var oauthScope = "offline_access dns.write user-api-tokens.write"
    var hetznerTokenValid = true
    var unavailableLocations: Set<String> = []
    var limitExceeded = false
    var bootSeconds: TimeInterval = 100
    var neverHealthy = false
    var pairStatus = 200
    var firewallBusyCount = 2
    var existingForeignDNS = false
    /// "METHOD host/path" keys that fail once with a dropped connection (a stand-in for a kill).
    var dropOnce: Set<String> = []

    // world
    private(set) var log: [String] = []
    private(set) var tunnels: [String: (id: String, name: String)] = [:]   // id -> tunnel
    private(set) var dns: [String: [String: Any]] = [:]                    // id -> record
    private(set) var servers: [Int64: [String: Any]] = [:]
    private(set) var serverBornAt: [Int64: Date] = [:]
    private(set) var firewalls: [Int64: [String: Any]] = [:]
    private(set) var userTokens: Set<String> = []
    private(set) var createdServerBodies: [[String: Any]] = []
    private(set) var createdFirewallBodies: [[String: Any]] = []
    private(set) var mintBodies: [[String: Any]] = []
    private(set) var pairBodies: [[String: Any]] = []
    private(set) var secretsSeenInHeaders: [String] = []
    private var nextID: Int64 = 100
    private var fwDeleteAttempts: [Int64: Int] = [:]

    func count(_ prefix: String) -> Int { lock.lock(); defer { lock.unlock() }; return log.filter { $0.hasPrefix(prefix) }.count }
    var allRequestLog: [String] { lock.lock(); defer { lock.unlock() }; return log }

    private func json(_ status: Int, _ obj: Any) -> HTTPResponse {
        HTTPResponse(status: status, body: (try? JSONSerialization.data(withJSONObject: obj)) ?? Data())
    }
    private func cf(_ result: Any) -> HTTPResponse { json(200, ["success": true, "errors": [], "result": result]) }
    private func cfFail(_ status: Int, _ msg: String) -> HTTPResponse {
        json(status, ["success": false, "errors": [["code": 1, "message": msg]], "result": NSNull()])
    }
    private func hz(_ status: Int, _ code: String, _ msg: String = "problem") -> HTTPResponse {
        json(status, ["error": ["code": code, "message": msg]])
    }

    func send(_ r: HTTPRequest) async throws -> HTTPResponse {
        lock.lock(); defer { lock.unlock() }
        let host = r.url.host ?? "", path = r.url.path
        let key = "\(r.method) \(host)\(path)"
        log.append(key)
        if dropOnce.contains(key) { dropOnce.remove(key); log.removeLast(); log.append("DROPPED " + key); throw URLError(.networkConnectionLost) }
        let body = (r.body.flatMap { try? JSONSerialization.jsonObject(with: $0) } as? [String: Any]) ?? [:]
        let q = Dictionary(uniqueKeysWithValues: (URLComponents(url: r.url, resolvingAgainstBaseURL: false)?.queryItems ?? []).map { ($0.name, $0.value ?? "") })
        switch host {
        case "dash.cloudflare.com": return oauth(path)
        case "api.cloudflare.com": return cloudflare(r, path: path, query: q, body: body)
        case "api.hetzner.cloud": return hetzner(r, path: path, query: q, body: body)
        default: return agent(host: host, r, path: path, body: body)
        }
    }

    private func oauth(_ path: String) -> HTTPResponse {
        json(200, ["access_token": "cf-access", "refresh_token": "cf-refresh", "expires_in": 3600, "scope": oauthScope])
    }

    private func cloudflare(_ r: HTTPRequest, path: String, query q: [String: String], body: [String: Any]) -> HTTPResponse {
        let p = path.replacingOccurrences(of: "/client/v4", with: "")
        let parts = p.split(separator: "/").map(String.init)
        switch (r.method, parts.first ?? "") {
        case ("GET", "zones") where parts.count == 1:
            return cf([["id": "zone1", "name": "example.com", "account": ["id": "acct1", "name": "A"]]])
        case (_, "zones") where parts.count >= 3 && parts[2] == "dns_records":
            switch r.method {
            case "GET":
                return cf(dns.values.filter { ($0["name"] as? String) == q["name"] })
            case "POST", "PUT":
                let id = parts.count == 4 ? parts[3] : "dns\(nextID)"; nextID += 1
                var rec = body; rec["id"] = id; dns[id] = rec
                return cf(rec)
            case "DELETE":
                guard dns.removeValue(forKey: parts[3]) != nil else { return cfFail(404, "not found") }
                return cf(["id": parts[3]])
            default: break
            }
        case (_, "accounts") where parts.count >= 3 && parts[2] == "cfd_tunnel":
            if parts.count == 3 {
                if r.method == "GET" {
                    return cf(tunnels.values.filter { $0.name == q["name"] }.map { ["id": $0.id, "name": $0.name] })
                }
                let id = "tun\(nextID)"; nextID += 1
                tunnels[id] = (id, body["name"] as? String ?? "")
                return cf(["id": id, "name": body["name"] ?? ""])
            }
            let id = parts[3]
            if parts.count == 5 && parts[4] == "token" { return cf("CONNECTOR-TOKEN-\(id)") }
            if parts.count == 5 && parts[4] == "configurations" { return cf([String: String]()) }
            if parts.count == 5 && parts[4] == "connections" { return cf([String: String]()) }
            if r.method == "DELETE" {
                guard tunnels.removeValue(forKey: id) != nil else { return cfFail(404, "tunnel not found") }
                return cf(["id": id])
            }
        case ("POST", "user"):
            guard oauthScope.contains("user-api-tokens.write") else { return cfFail(403, "forbidden") }
            mintBodies.append(body)
            let id = "utok\(nextID)"; nextID += 1
            userTokens.insert(id)
            return cf(["id": id, "value": "AGENT-API-TOKEN-\(id)"])
        case ("DELETE", "user"):
            let id = parts.last!
            guard userTokens.remove(id) != nil else { return cfFail(404, "gone") }
            return cf(["id": id])
        default: break
        }
        return cfFail(404, "unknown route \(r.method) \(p)")
    }

    private func hetzner(_ r: HTTPRequest, path: String, query q: [String: String], body: [String: Any]) -> HTTPResponse {
        if let auth = r.headers["Authorization"] { secretsSeenInHeaders.append(auth) }
        guard hetznerTokenValid else { return hz(401, "unauthorized", "unable to authenticate") }
        let parts = path.replacingOccurrences(of: "/v1", with: "").split(separator: "/").map(String.init)
        switch (r.method, parts.first ?? "", parts.count) {
        case ("GET", "servers", 1):
            let found = servers.values.filter { q["name"] == nil || ($0["name"] as? String) == q["name"] }
            return json(200, ["servers": Array(found).map(serverView)])
        case ("POST", "servers", 1):
            let loc = body["location"] as? String ?? ""
            if limitExceeded { return hz(403, "resource_limit_exceeded", "server limit reached") }
            if unavailableLocations.contains(loc) { return hz(412, "resource_unavailable", "server type cx23 is unavailable in \(loc)") }
            createdServerBodies.append(body)
            let id = nextID; nextID += 1
            var s = body; s["id"] = id; s["status"] = "initializing"
            servers[id] = s; serverBornAt[id] = clock
            return json(201, ["server": serverView(s)])
        case ("GET", "servers", 2):
            guard let id = Int64(parts[1]), let s = servers[id] else { return hz(404, "not_found", "server not found") }
            return json(200, ["server": serverView(s)])
        case ("DELETE", "servers", 2):
            guard let id = Int64(parts[1]), servers.removeValue(forKey: id) != nil else { return hz(404, "not_found") }
            return json(200, ["action": [:]])
        case ("GET", "firewalls", 1):
            let found = firewalls.values.filter { q["name"] == nil || ($0["name"] as? String) == q["name"] }
            return json(200, ["firewalls": Array(found)])
        case ("POST", "firewalls", 1):
            createdFirewallBodies.append(body)
            let id = nextID; nextID += 1
            var f = body; f["id"] = id; firewalls[id] = f
            return json(201, ["firewall": f])
        case ("DELETE", "firewalls", 2):
            guard let id = Int64(parts[1]), firewalls[id] != nil else { return hz(404, "not_found") }
            fwDeleteAttempts[id, default: 0] += 1
            if fwDeleteAttempts[id]! <= firewallBusyCount { return hz(409, "resource_in_use", "firewall in use") }
            firewalls.removeValue(forKey: id)
            return json(200, [:])
        default: return hz(404, "not_found", "unknown route")
        }
    }

    private func serverView(_ s: [String: Any]) -> [String: Any] {
        var v = s
        v["public_net"] = ["ipv4": ["ip": "203.0.113.7"]]
        return v
    }

    private func agent(host: String, _ r: HTTPRequest, path: String, body: [String: Any]) -> HTTPResponse {
        if path == "/healthz" {
            let up = !neverHealthy && serverBornAt.values.contains { clock.timeIntervalSince($0) >= bootSeconds }
            return up ? json(200, ["ok": true]) : json(530, [:])
        }
        if path == "/pair/complete" {
            pairBodies.append(body)
            if pairStatus == 200 { return json(200, ["device_id": "dev1", "name": body["device_name"] ?? "", "token": "bdv_DEVICE-TOKEN"]) }
            return json(pairStatus, ["error": "nope"])
        }
        return json(404, [:])
    }

    // test-side helpers
    func removeServerBehindBack() { lock.lock(); servers.removeAll(); lock.unlock() }
}

@MainActor
final class FakeAuthPresenter: CloudflareWebAuthPresenter {
    var cancel = false
    private(set) var urls: [URL] = []
    func authenticate(url: URL, callbackScheme: String) async throws -> URL {
        urls.append(url)
        if cancel { throw OAuthCancelled() }
        let state = URLComponents(url: url, resolvingAgainstBaseURL: false)!.queryItems!.first { $0.name == "state" }!.value!
        return URL(string: "bordo://cloudflare/callback?code=CODE&state=\(state)")!
    }
}

@MainActor
final class FakeProfileSink: SetupProfileSink {
    private(set) var saved: [(ServerProfile, ServerSecrets)] = []
    private(set) var deleted: [UUID] = []
    func saveProfile(_ profile: ServerProfile, secrets: ServerSecrets) { saved.append((profile, secrets)) }
    func deleteProfile(id: UUID) { deleted.append(id) }
}

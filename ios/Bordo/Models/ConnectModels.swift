import Foundation

// Models for the Connect screens: GitHub, MCP servers, secrets and services. Built from the loose
// JSON helper like the rest of the app, so a missing field or a state this app has never heard of
// degrades to a neutral value instead of failing the whole screen.

// MARK: GitHub

/// Where GitHub stands, from `GET /v1/setup/status` (connected, device flow available) and
/// `GET /v1/github/status` (who the stored token belongs to).
struct GitHubStatus: Equatable {
    var connected: Bool
    var deviceReady: Bool
    var login: String?
    /// False when the stored token exists but GitHub no longer accepts it.
    var tokenValid: Bool?

    init(connected: Bool = false, deviceReady: Bool = false, login: String? = nil, tokenValid: Bool? = nil) {
        self.connected = connected; self.deviceReady = deviceReady; self.login = login; self.tokenValid = tokenValid
    }

    init(setup: JSON, github: JSON) {
        let token = github["user_token"]
        connected = setup["github_connected"].bool ?? github["user_authorized"].bool ?? false
        deviceReady = setup["github_device_ready"].bool ?? false
        let l = token["login"].str
        login = l.isEmpty ? nil : l
        tokenValid = token["valid"].bool
    }
}

/// `POST /v1/github/device/start`.
struct DeviceStart: Equatable {
    var userCode: String
    var verificationURI: String
    var expiresIn: Int
    var interval: Int

    init(userCode: String, verificationURI: String, expiresIn: Int = 900, interval: Int = 5) {
        self.userCode = userCode; self.verificationURI = verificationURI; self.expiresIn = expiresIn; self.interval = interval
    }

    init(json: JSON) {
        userCode = json["user_code"].str
        verificationURI = json["verification_uri"].str
        expiresIn = Int(json["expires_in"].double ?? 900)
        interval = Int(json["interval"].double ?? 5)
    }

    /// Only an https link is offered to the user; anything else is shown as text.
    var verificationURL: URL? {
        guard let u = URL(string: verificationURI), u.scheme?.lowercased() == "https", u.host != nil else { return nil }
        return u
    }
}

/// `GET /v1/github/device/status`.
struct DeviceStatus: Equatable {
    enum Kind: Equatable { case idle, pending, connected, expired, denied, error, unknown(String) }
    var kind: Kind
    var login: String?
    var warning: String?
    var error: String?

    init(kind: Kind, login: String? = nil, warning: String? = nil, error: String? = nil) {
        self.kind = kind; self.login = login; self.warning = warning; self.error = error
    }

    init(json: JSON) {
        switch json["status"].str {
        case "idle", "": kind = .idle
        case "pending": kind = .pending
        case "connected": kind = .connected
        case "expired": kind = .expired
        case "denied": kind = .denied
        case "error": kind = .error
        case let other: kind = .unknown(other)
        }
        login = json["login"].string.flatMap { $0.isEmpty ? nil : $0 }
        warning = json["warning"].string.flatMap { $0.isEmpty ? nil : $0 }
        error = json["error"].string.flatMap { $0.isEmpty ? nil : $0 }
    }
}

// MARK: MCP servers

enum MCPState: Equatable {
    case connected, connecting, restarting, failed, disabled, needsAuth
    case unknown(String)

    init(_ raw: String) {
        switch raw {
        case "connected": self = .connected
        case "connecting": self = .connecting
        case "restarting": self = .restarting
        case "failed": self = .failed
        case "disabled": self = .disabled
        case "needs_auth": self = .needsAuth
        default: self = .unknown(raw)
        }
    }

    /// Text for the badge. Reuses StatusBadge's colour words where one fits.
    var label: String {
        switch self {
        case .connected: return "connected"
        case .connecting: return "connecting"
        case .restarting: return "restarting"
        case .failed: return "failed"
        case .disabled: return "disabled"
        case .needsAuth: return "sign in"
        case .unknown(let s): return s.isEmpty ? "unknown" : s
        }
    }
}

enum MCPAuth: Equatable {
    case none, header, oauth
    /// Signs in with Bordo's own GitHub login (the GitHub catalog entry).
    case github
    case unknown(String)
    init(_ raw: String) {
        switch raw {
        case "none", "": self = .none
        case "header": self = .header
        case "oauth": self = .oauth
        case "github": self = .github
        default: self = .unknown(raw)
        }
    }
}

/// One entry of `GET /integrations/mcp`. The agent never sends a credential, so none is modelled.
struct MCPServer: Identifiable, Equatable {
    var id: String { name }
    let name: String
    let url: String
    let source: String
    let state: MCPState
    let error: String
    let tools: Int
    let auth: MCPAuth
    let autoApprove: Bool

    init(json: JSON) {
        name = json["name"].str
        url = json["url"].str
        source = json["source"].str
        state = MCPState(json["state"].str)
        error = json["error"].str
        tools = Int(json["tools"].double ?? 0)
        auth = MCPAuth(json["auth"].str)
        autoApprove = json["auto_approve"].bool ?? false
    }

    /// Only servers added from the app can be removed from it; the ones in mcp.json are the owner's file.
    var canDelete: Bool { source == "app" }
    var needsSignIn: Bool { state == .needsAuth }
}

/// `POST /integrations/mcp/{name}/oauth/start`.
struct OAuthStart: Equatable {
    var authorizationURL: URL?
    var state: String
    var expiresIn: Int

    init(json: JSON) {
        authorizationURL = URL(string: json["authorization_url"].str)
        state = json["state"].str
        expiresIn = Int(json["expires_in"].double ?? 600)
    }
}

// MARK: Secrets and services

struct SecretRequirement: Identifiable, Equatable {
    var id: String { path + "/" + name }
    let name: String
    let path: String
    let present: Bool
    init(json: JSON) { name = json["name"].str; path = json["path"].str; present = json["present"].bool ?? false }
}

/// `GET /ops/secrets`: which secrets exist in Infisical, by name. Never a value.
struct OpsSecrets: Equatable {
    let configured: Bool
    /// "local" (kept on the server itself) or "infisical". Empty when the agent is older than this field.
    let backend: String
    let siteURL: String
    let projectID: String
    let environment: String
    let required: [SecretRequirement]
    let optional: [SecretRequirement]
    let error: String?

    init(json: JSON) {
        configured = json["configured"].bool ?? false
        backend = json["backend"].str
        siteURL = json["site_url"].str
        projectID = json["project_id"].str
        environment = json["environment"].str
        required = json["required"].array.map(SecretRequirement.init)
        optional = json["optional"].array.map(SecretRequirement.init)
        error = json["error"].string.flatMap { $0.isEmpty ? nil : $0 }
    }

    var missingRequired: [SecretRequirement] { required.filter { !$0.present } }
    var isLocal: Bool { backend == "local" }

    /// The Infisical web app, if the agent reported a site that is an https URL.
    var infisicalURL: URL? {
        guard let u = URL(string: siteURL), u.scheme?.lowercased() == "https", u.host != nil else { return nil }
        return u
    }
}

struct ServiceInfo: Identifiable, Equatable {
    var id: String { name }
    let name: String
    let state: String
    let uptimeSeconds: Int?
    init(json: JSON) {
        name = json["name"].str
        state = json["state"].str
        uptimeSeconds = json["uptime_seconds"].double.map { Int($0) }
    }
}

/// `GET /ops/status`.
struct OpsStatus: Equatable {
    let supervisor: Bool
    let services: [ServiceInfo]
    let restartable: [String]

    init(json: JSON) {
        supervisor = json["supervisor"].bool ?? false
        services = json["services"].array.map(ServiceInfo.init)
        restartable = json["restartable"].array.compactMap { $0.string }
    }

    func canRestart(_ service: String) -> Bool { supervisor && restartable.contains(service) }
}

// MARK: MCP catalog

/// How a catalog server signs in. Anything this app version does not know is kept as `.unknown` and
/// shown disabled, so a newer agent can add kinds without breaking an older app.
enum CatalogAuth: Equatable {
    case oauth, none, token
    /// Reuses the GitHub login Bordo already has (device flow in the browser); a pasted token stays available as a fallback.
    case github
    case unknown(String)

    init(_ raw: String) {
        switch raw {
        case "oauth": self = .oauth
        case "none": self = .none
        case "token": self = .token
        case "github": self = .github
        default: self = .unknown(raw)
        }
    }
}

/// What the token sheet shows for a `token` entry. The agent builds the header itself; the app only
/// sends the token, so none of these fields can change how it is used.
struct CatalogToken: Equatable {
    var label: String
    var placeholder: String
    var createURL: String
    var help: String

    init(json: JSON) {
        let l = json["label"].str, p = json["placeholder"].str
        label = l.isEmpty ? "Access token" : l
        placeholder = p.isEmpty ? "Token" : p
        createURL = json["create_url"].str
        help = json["help"].str
    }

    static let fallback = CatalogToken(json: .null)

    /// Only an https link is offered; anything else is dropped rather than opened.
    var createLink: URL? {
        guard let u = URL(string: createURL), u.scheme?.lowercased() == "https", u.host != nil else { return nil }
        return u
    }
}

/// One entry of `GET /integrations/catalog`.
struct CatalogEntry: Identifiable, Equatable {
    let id: String
    let name: String
    let description: String
    let category: String
    let auth: CatalogAuth
    let url: String
    let token: CatalogToken?
    /// Already added on the server (by address), as the catalog response says.
    let installed: Bool
    let state: MCPState?

    /// An entry without an id cannot be added, so it is dropped instead of shown.
    init?(json: JSON) {
        let id = json["id"].str
        guard !id.isEmpty else { return nil }
        self.id = id
        let n = json["name"].str
        name = n.isEmpty ? id : n
        description = json["description"].str
        let c = json["category"].str
        category = c.isEmpty ? CatalogEntry.otherCategory : c
        auth = CatalogAuth(json["auth"].str)
        url = json["url"].str
        if case .object = json["token"] { token = CatalogToken(json: json["token"]) } else { token = nil }
        installed = json["installed"].bool ?? false
        let s = json["state"].str
        state = s.isEmpty ? nil : MCPState(s)
    }

    static let otherCategory = "Other"

    /// Can this app version connect it? An unknown sign-in kind cannot.
    var isSupported: Bool {
        if case .unknown = auth { return false }
        return true
    }

    /// The first letter or digit of the name, for the avatar.
    var monogram: String {
        let c = name.first { $0.isLetter || $0.isNumber } ?? id.first { $0.isLetter || $0.isNumber }
        return c.map { String($0).uppercased() } ?? "•"
    }

    /// Hue in 0..<1 derived from the id, the same on every launch (Swift's own hashing is not).
    var hue: Double { stableHue(id) }
}

/// FNV-1a over the UTF-8 bytes, so an avatar keeps its colour across launches and devices.
func stableHue(_ s: String) -> Double {
    var h: UInt64 = 0xcbf29ce484222325
    for b in s.utf8 { h ^= UInt64(b); h = h &* 0x100000001b3 }
    return Double(h % 360) / 360.0
}

struct CatalogGroup: Identifiable, Equatable {
    var id: String { category }
    let category: String
    let entries: [CatalogEntry]
}

/// How one catalog row looks right now.
enum CatalogRowStatus: Equatable {
    case available
    case working
    case connected(tools: Int?)
    case needsSignIn
    case failed(String)
    /// Added, but in a state with no special treatment (disabled, restarting, unknown).
    case added(String)
    case unsupported
}

extension CatalogEntry {
    static let categoryOrder = ["Code & DevOps", "Productivity", "Business"]

    /// Groups in a fixed, sensible order (the known categories first, the rest alphabetical), entries by
    /// name within each. Independent of the order the agent sent, which is only a courtesy.
    static func grouped(_ entries: [CatalogEntry], matching query: String = "") -> [CatalogGroup] {
        let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let kept = q.isEmpty ? entries : entries.filter {
            $0.name.lowercased().contains(q) || $0.description.lowercased().contains(q)
                || $0.category.lowercased().contains(q) || $0.id.lowercased().contains(q)
        }
        let byCategory = Dictionary(grouping: kept, by: \.category)
        func rank(_ c: String) -> Int { categoryOrder.firstIndex(of: c) ?? categoryOrder.count }
        return byCategory.keys
            .sorted { (rank($0), $0.lowercased()) < (rank($1), $1.lowercased()) }
            .map { c in
                CatalogGroup(category: c, entries: byCategory[c]!.sorted {
                    ($0.name.lowercased(), $0.id) < ($1.name.lowercased(), $1.id)
                })
            }
    }
}

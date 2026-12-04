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
    case unknown(String)
    init(_ raw: String) {
        switch raw {
        case "none", "": self = .none
        case "header": self = .header
        case "oauth": self = .oauth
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
    let siteURL: String
    let projectID: String
    let environment: String
    let required: [SecretRequirement]
    let optional: [SecretRequirement]
    let error: String?

    init(json: JSON) {
        configured = json["configured"].bool ?? false
        siteURL = json["site_url"].str
        projectID = json["project_id"].str
        environment = json["environment"].str
        required = json["required"].array.map(SecretRequirement.init)
        optional = json["optional"].array.map(SecretRequirement.init)
        error = json["error"].string.flatMap { $0.isEmpty ? nil : $0 }
    }

    var missingRequired: [SecretRequirement] { required.filter { !$0.present } }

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

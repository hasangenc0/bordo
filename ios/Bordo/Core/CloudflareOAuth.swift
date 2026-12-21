import CryptoKit
import Foundation
import Security

// MARK: - Transport

struct HTTPRequest: Sendable, Equatable {
    var url: URL
    var method: String = "GET"
    var headers: [String: String] = [:]
    var body: Data?
    /// Use a brand-new, cache-less connection. For polling something that is expected to change from
    /// "not there" to "there", so an earlier error is never replayed from a cache or a pooled connection.
    var fresh = false
}

struct HTTPResponse: Sendable, Equatable {
    var status: Int
    var body: Data
}

/// Injectable network seam so OAuth and API logic are testable without a network.
protocol HTTPTransport: Sendable {
    func send(_ request: HTTPRequest) async throws -> HTTPResponse
}

struct URLSessionTransport: HTTPTransport {
    var session: URLSession = .shared

    func send(_ request: HTTPRequest) async throws -> HTTPResponse {
        var r = URLRequest(url: request.url)
        r.httpMethod = request.method
        r.httpBody = request.body
        for (k, v) in request.headers { r.setValue(v, forHTTPHeaderField: k) }
        var session = session
        if request.fresh {
            let cfg = URLSessionConfiguration.ephemeral
            cfg.urlCache = nil
            cfg.requestCachePolicy = .reloadIgnoringLocalAndRemoteCacheData
            cfg.timeoutIntervalForRequest = 10
            cfg.waitsForConnectivity = false
            session = URLSession(configuration: cfg)
            r.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
            r.setValue("no-cache", forHTTPHeaderField: "Cache-Control")
        }
        defer { if request.fresh { session.invalidateAndCancel() } }
        let (data, resp) = try await session.data(for: r)
        return HTTPResponse(status: (resp as? HTTPURLResponse)?.statusCode ?? 0, body: data)
    }
}

// MARK: - Token

/// OAuth token set. Never printable: description/debugDescription are redacted.
struct CloudflareToken: Codable, Equatable, CustomStringConvertible, CustomDebugStringConvertible, Sendable {
    var accessToken: String
    var refreshToken: String?
    var expiresAt: Date
    var scope: String

    init(accessToken: String, refreshToken: String?, expiresAt: Date, scope: String) {
        self.accessToken = accessToken
        self.refreshToken = refreshToken
        self.expiresAt = expiresAt
        self.scope = scope
    }

    var granted: Set<String> { Set(scope.split(whereSeparator: { $0 == " " || $0 == "," }).map(String.init)) }
    func hasScope(_ s: String) -> Bool { granted.contains(s) }
    func isExpired(skew: TimeInterval = 60, now: Date = Date()) -> Bool {
        now.addingTimeInterval(skew) >= expiresAt
    }

    var description: String { "CloudflareToken(<redacted>)" }
    var debugDescription: String { "CloudflareToken(<redacted>)" }
}

/// Wire format of the token endpoint.
struct CloudflareTokenResponse: Decodable {
    var access_token: String
    var refresh_token: String?
    var expires_in: Double?
    var scope: String?
}

// MARK: - Token store

protocol CloudflareTokenStore: Sendable {
    func load() -> CloudflareToken?
    func save(_ token: CloudflareToken)
    func clear()
}

final class InMemoryCloudflareTokenStore: CloudflareTokenStore, @unchecked Sendable {
    private let lock = NSLock()
    private var token: CloudflareToken?
    init(_ token: CloudflareToken? = nil) { self.token = token }
    func load() -> CloudflareToken? { lock.lock(); defer { lock.unlock() }; return token }
    func save(_ token: CloudflareToken) { lock.lock(); self.token = token; lock.unlock() }
    func clear() { lock.lock(); token = nil; lock.unlock() }
}

/// Keychain-backed store. AfterFirstUnlock so a push or background task can use it while locked.
struct KeychainCloudflareTokenStore: CloudflareTokenStore {
    var service = "io.bordo.ios.cloudflare"
    var account = "oauth-token"

    private var base: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: service,
         kSecAttrAccount as String: account]
    }

    func load() -> CloudflareToken? {
        var q = base
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: AnyObject?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let d = out as? Data else { return nil }
        return try? JSONDecoder().decode(CloudflareToken.self, from: d)
    }

    func save(_ token: CloudflareToken) {
        guard let data = try? JSONEncoder().encode(token) else { return }
        SecItemDelete(base as CFDictionary)
        var add = base
        add[kSecValueData as String] = data
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        SecItemAdd(add as CFDictionary, nil)
    }

    func clear() { SecItemDelete(base as CFDictionary) }
}

// MARK: - OAuth

enum CloudflareOAuthError: Error, Equatable {
    case stateMismatch
    case provider(error: String, description: String?)
    case missingCode
    case unexpectedCallback
    case noRefreshToken
    case http(status: Int, body: String)
    case malformedResponse
    case randomFailure
}

struct PKCE: Equatable, Sendable {
    let verifier: String
    var challenge: String { Self.challenge(for: verifier) }

    /// 32 random bytes -> 43 char base64url verifier.
    static func generate() throws -> PKCE {
        PKCE(verifier: base64URL(try randomBytes(32)))
    }

    static func challenge(for verifier: String) -> String {
        base64URL(Data(SHA256.hash(data: Data(verifier.utf8))))
    }

    static func randomBytes(_ n: Int) throws -> Data {
        var b = [UInt8](repeating: 0, count: n)
        guard SecRandomCopyBytes(kSecRandomDefault, n, &b) == errSecSuccess else {
            throw CloudflareOAuthError.randomFailure
        }
        return Data(b)
    }

    static func base64URL(_ d: Data) -> String {
        d.base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }
}

struct CloudflareCallback: Equatable, Sendable {
    var code: String
    /// Scopes the user left enabled, when the provider reported them on the callback.
    var grantedScopes: Set<String>?
}

struct CloudflareOAuth: Sendable {
    static let clientID = "ed02269e4e5b954a3faf77a28a0f51b8"
    static let authorizeEndpoint = URL(string: "https://dash.cloudflare.com/oauth2/auth")!
    static let tokenEndpoint = URL(string: "https://dash.cloudflare.com/oauth2/token")!
    static let redirectURI = "https://oauth.pairagent.com/callback"
    static let callbackScheme = "bordo"
    static let scopes = ["offline_access", "teams-connectors.write", "dns.write", "zone.write",
                         "access-app.write", "access-service-token.write", "user-api-tokens.write"]
    /// The one scope the user may decline on the consent screen.
    static let sensitiveScope = "user-api-tokens.write"

    var clientID = CloudflareOAuth.clientID
    var transport: HTTPTransport
    var now: @Sendable () -> Date = { Date() }

    init(transport: HTTPTransport = URLSessionTransport(), now: @escaping @Sendable () -> Date = { Date() }) {
        self.transport = transport
        self.now = now
    }

    static func randomState() throws -> String { PKCE.base64URL(try PKCE.randomBytes(16)) }

    func authorizeURL(challenge: String, state: String) -> URL {
        var c = URLComponents(url: Self.authorizeEndpoint, resolvingAgainstBaseURL: false)!
        c.queryItems = [
            URLQueryItem(name: "response_type", value: "code"),
            URLQueryItem(name: "client_id", value: clientID),
            URLQueryItem(name: "redirect_uri", value: Self.redirectURI),
            URLQueryItem(name: "scope", value: Self.scopes.joined(separator: " ")),
            URLQueryItem(name: "state", value: state),
            URLQueryItem(name: "code_challenge", value: challenge),
            URLQueryItem(name: "code_challenge_method", value: "S256"),
        ]
        return c.url!
    }

    func parseCallback(_ url: URL, expectedState: String) throws -> CloudflareCallback {
        guard url.scheme?.lowercased() == Self.callbackScheme, url.host?.lowercased() == "cloudflare",
              url.path == "/callback",
              let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems
        else { throw CloudflareOAuthError.unexpectedCallback }
        func q(_ n: String) -> String? { items.first { $0.name == n }?.value }
        if let err = q("error") {
            if let s = q("state"), s != expectedState { throw CloudflareOAuthError.stateMismatch }
            throw CloudflareOAuthError.provider(error: err, description: q("error_description"))
        }
        guard q("state") == expectedState else { throw CloudflareOAuthError.stateMismatch }
        guard let code = q("code"), !code.isEmpty else { throw CloudflareOAuthError.missingCode }
        let scopes = q("scope").map { Set($0.split(whereSeparator: { $0 == " " || $0 == "," }).map(String.init)) }
        return CloudflareCallback(code: code, grantedScopes: scopes)
    }

    func exchange(code: String, verifier: String) async throws -> CloudflareToken {
        try await tokenRequest([
            ("grant_type", "authorization_code"), ("client_id", clientID),
            ("redirect_uri", Self.redirectURI), ("code", code), ("code_verifier", verifier),
        ], previous: nil)
    }

    /// Refresh. If the server rotates the refresh token the new one is used, otherwise the old one is kept.
    func refresh(_ token: CloudflareToken) async throws -> CloudflareToken {
        guard let rt = token.refreshToken else { throw CloudflareOAuthError.noRefreshToken }
        return try await tokenRequest([
            ("grant_type", "refresh_token"), ("client_id", clientID), ("refresh_token", rt),
        ], previous: token)
    }

    private func tokenRequest(_ fields: [(String, String)], previous: CloudflareToken?) async throws -> CloudflareToken {
        var allowed = CharacterSet.alphanumerics
        allowed.insert(charactersIn: "-._~")
        let body = fields.map { k, v in
            "\(k)=\(v.addingPercentEncoding(withAllowedCharacters: allowed) ?? v)"
        }.joined(separator: "&")
        let resp = try await transport.send(HTTPRequest(
            url: Self.tokenEndpoint, method: "POST",
            headers: ["Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"],
            body: Data(body.utf8)))
        guard (200..<300).contains(resp.status) else {
            // The body of an error response carries no secrets, but cap it anyway.
            throw CloudflareOAuthError.http(status: resp.status, body: String(decoding: resp.body.prefix(500), as: UTF8.self))
        }
        guard let r = try? JSONDecoder().decode(CloudflareTokenResponse.self, from: resp.body) else {
            throw CloudflareOAuthError.malformedResponse
        }
        return CloudflareToken(
            accessToken: r.access_token,
            refreshToken: r.refresh_token ?? previous?.refreshToken,
            expiresAt: now().addingTimeInterval(r.expires_in ?? 3600),
            scope: r.scope ?? previous?.scope ?? "")
    }
}

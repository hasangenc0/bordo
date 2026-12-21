import AuthenticationServices
import Foundation
import UIKit

// MARK: - Web auth presenter

/// Opens the Cloudflare consent page and returns the URL it redirected the app to. A protocol so
/// tests inject a fake instead of ASWebAuthenticationSession.
@MainActor protocol CloudflareWebAuthPresenter: AnyObject {
    func authenticate(url: URL, callbackScheme: String) async throws -> URL
}

/// The real thing: the redirect https://oauth.pairagent.com/callback bounces to
/// bordo://cloudflare/callback, which ASWebAuthenticationSession hands back here.
@MainActor
final class SystemCloudflareWebAuthPresenter: NSObject, CloudflareWebAuthPresenter, ASWebAuthenticationPresentationContextProviding {
    private var session: ASWebAuthenticationSession?

    func authenticate(url: URL, callbackScheme: String = CloudflareOAuth.callbackScheme) async throws -> URL {
        try await withCheckedThrowingContinuation { (cont: CheckedContinuation<URL, Error>) in
            let s = ASWebAuthenticationSession(url: url, callbackURLScheme: callbackScheme) { [weak self] callback, error in
                self?.session = nil
                if let error {
                    if (error as? ASWebAuthenticationSessionError)?.code == .canceledLogin {
                        cont.resume(throwing: OAuthCancelled())
                    } else {
                        cont.resume(throwing: error)
                    }
                } else if let callback {
                    cont.resume(returning: callback)
                } else {
                    cont.resume(throwing: OAuthCancelled())
                }
            }
            s.presentationContextProvider = self
            s.prefersEphemeralWebBrowserSession = false
            session = s
            if !s.start() {
                session = nil
                cont.resume(throwing: CloudflareSessionError.couldNotOpenSignIn)
            }
        }
    }

    func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        return scenes.flatMap(\.windows).first(where: \.isKeyWindow) ?? scenes.first?.windows.first ?? ASPresentationAnchor()
    }
}

// MARK: - Session (sign-in, refresh, rotation)

enum CloudflareSessionError: Error, Equatable {
    case signInRequired
    case couldNotOpenSignIn
}

/// Owns the Cloudflare OAuth token. Cloudflare rotates the refresh token on every refresh, so a
/// refresh is serialized (one at a time) and the new token set is saved before it is handed out.
actor CloudflareSession {
    private let oauth: CloudflareOAuth
    private let store: CloudflareTokenStore
    private let now: @Sendable () -> Date
    private var inFlight: Task<CloudflareToken, Error>?

    init(oauth: CloudflareOAuth, store: CloudflareTokenStore, now: @escaping @Sendable () -> Date = { Date() }) {
        self.oauth = oauth
        self.store = store
        self.now = now
    }

    var hasToken: Bool { store.load() != nil }
    var currentToken: CloudflareToken? { store.load() }

    /// Runs the consent page. Returns the stored token and which scopes were granted.
    func signIn(presenter: any CloudflareWebAuthPresenter) async throws -> CloudflareToken {
        let pkce = try PKCE.generate()
        let state = try CloudflareOAuth.randomState()
        let url = oauth.authorizeURL(challenge: pkce.challenge, state: state)
        let callbackURL = try await presenter.authenticate(url: url, callbackScheme: CloudflareOAuth.callbackScheme)
        let cb = try oauth.parseCallback(callbackURL, expectedState: state)
        var token = try await oauth.exchange(code: cb.code, verifier: pkce.verifier)
        // When the token response does not list scopes, the callback may have.
        if token.scope.isEmpty, let granted = cb.grantedScopes { token.scope = granted.sorted().joined(separator: " ") }
        store.save(token)
        return token
    }

    /// A valid access token, refreshing (and persisting the rotated refresh token) when needed.
    func accessToken() async throws -> String {
        guard let t = store.load() else { throw CloudflareSessionError.signInRequired }
        if !t.isExpired(now: now()) { return t.accessToken }
        if let inFlight { return try await inFlight.value.accessToken }
        let oauth = self.oauth, store = self.store
        let task = Task<CloudflareToken, Error> {
            do {
                let fresh = try await oauth.refresh(t)
                store.save(fresh)  // before anyone uses it: the old refresh token is now dead
                return fresh
            } catch CloudflareOAuthError.http(let status, _) where status == 400 || status == 401 {
                throw CloudflareSessionError.signInRequired
            } catch CloudflareOAuthError.noRefreshToken {
                throw CloudflareSessionError.signInRequired
            }
        }
        inFlight = task
        defer { inFlight = nil }
        return try await task.value.accessToken
    }

    func signOut() { store.clear() }
}

// MARK: - Extra Cloudflare calls

extension CloudflareAPI {
    static let tunnelWriteGroup = "c07321b023e944ff818fec44d8203567"
    static let accountSettingsReadGroup = "c1fde68c7bcc44588cbb6ddbc16d6480"

    /// The token the server's agent keeps: DNS Write + Zone Read on the zone and Cloudflare Tunnel
    /// Write + Account Settings Read on the account. Needs the sensitive scope.
    func mintAgentToken(name: String, zoneID: String, accountID: String) async throws -> CloudflareMintedToken {
        struct R: Decodable { var id: String; var value: String }
        let body: [String: Any] = [
            "name": name,
            "policies": [
                ["effect": "allow",
                 "resources": ["com.cloudflare.api.account.zone.\(zoneID)": "*"],
                 "permission_groups": [["id": Self.dnsWriteGroup], ["id": Self.zoneReadGroup]]],
                ["effect": "allow",
                 "resources": ["com.cloudflare.api.account.\(accountID)": "*"],
                 "permission_groups": [["id": Self.tunnelWriteGroup], ["id": Self.accountSettingsReadGroup]]],
            ] as [[String: Any]],
        ]
        do {
            let r: R = try await call("POST", "/user/tokens", body: body)
            return CloudflareMintedToken(id: r.id, value: r.value)
        } catch CloudflareAPIError.api(let status, _) where status == 403 {
            throw CloudflareAPIError.sensitiveScopeMissing
        }
    }

    /// Best effort: revoking needs the sensitive scope too, and a token that is already gone is fine.
    func deleteUserToken(id: String) async throws {
        do { let _: Empty = try await call("DELETE", "/user/tokens/\(id)") } catch CloudflareAPIError.api(let status, _) where status == 404 {}
    }

    /// Removes the tunnel (closing live connections first) and the CNAME Bordo made for it.
    /// Everything already gone counts as done; a record Bordo does not own is left alone.
    func removeTunnel(accountID: String, tunnelID: String, zoneID: String?, hostname: String?) async throws {
        let base = "/accounts/\(accountID)/cfd_tunnel/\(tunnelID)"
        _ = try? await call("DELETE", base + "/connections", as: Empty.self)
        do {
            let _: Empty = try await call("DELETE", base)
        } catch CloudflareAPIError.api(let status, _) where status == 404 {}
        guard let zoneID, let hostname else { return }
        struct Rec: Decodable { var id: String; var type: String; var content: String?; var comment: String? }
        let recs: [Rec] = try await call("GET", "/zones/\(zoneID)/dns_records", query: ["name": hostname])
        let target = "\(tunnelID).cfargotunnel.com"
        for r in recs where r.type == "CNAME" && r.content == target && r.comment == Self.ownerComment {
            do {
                let _: Empty = try await call("DELETE", "/zones/\(zoneID)/dns_records/\(r.id)")
            } catch CloudflareAPIError.api(let status, _) where status == 404 {}
        }
    }
}

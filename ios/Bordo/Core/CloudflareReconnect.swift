import Foundation

/// What the Server screen needs to repair a server's Cloudflare connection. `AgentClient` implements it.
protocol CloudflareReconnectAPI: Sendable {
    func cloudflareStatus() async throws -> CloudflareServerStatus
    /// Sends a freshly made Cloudflare API token to the server. The token is sent, never kept.
    func cloudflareSendToken(_ token: String) async throws
}

struct CloudflareServerStatus: Equatable, Sendable {
    var connected: Bool
    /// "phone" (sent from this app), "environment" (set when the server was installed) or "".
    var source: String
    /// The server's public hostname, when it knows it.
    var hostname: String
}

extension AgentClient: CloudflareReconnectAPI {
    func cloudflareStatus() async throws -> CloudflareServerStatus {
        let j = try await send("/cloudflare/status")
        return CloudflareServerStatus(connected: j["connected"].bool ?? false, source: j["source"].string ?? "",
                                      hostname: j["hostname"].string ?? "")
    }

    func cloudflareSendToken(_ token: String) async throws {
        try await send("/cloudflare/token", method: "PUT", body: ["token": .string(token)])
    }
}

enum CloudflareReconnectError: Error, Equatable, LocalizedError {
    /// The user left "manage API tokens" off the consent screen.
    case permissionDeclined
    case noDomain(String)
    case unknownHostname

    var errorDescription: String? {
        switch self {
        case .permissionDeclined:
            return "Cloudflare did not give Bordo permission to make the server's access token. Try again and leave \"manage API tokens\" switched on."
        case .noDomain(let host):
            return "\(host) is not on the Cloudflare account you signed in with. Sign in with the account that owns the domain."
        case .unknownHostname:
            return "This server did not say which domain it uses, so the app cannot pick the right one."
        }
    }
}

/// Uses the user's Cloudflare login to make a narrow token (DNS and tunnel for the server's own domain)
/// and sends it to the server. Each step is a closure so tests run without Cloudflare.
struct CloudflareReconnector: Sendable {
    var signIn: @Sendable () async throws -> CloudflareToken
    var listZones: @Sendable () async throws -> [CloudflareZone]
    var mint: @Sendable (_ name: String, _ zoneID: String, _ accountID: String) async throws -> CloudflareMintedToken
    var sendToken: @Sendable (_ token: String) async throws -> Void
    var now: @Sendable () -> Date = { Date() }

    func run(hostname: String) async throws {
        let host = hostname.trimmingCharacters(in: .whitespaces).lowercased()
        guard !host.isEmpty, !host.contains("/") else { throw CloudflareReconnectError.unknownHostname }
        let token = try await signIn()
        // An empty scope list means the response did not say; Cloudflare then answers 403 at the mint step.
        if !token.scope.isEmpty, !token.hasScope(CloudflareOAuth.sensitiveScope) { throw CloudflareReconnectError.permissionDeclined }
        guard let zone = Self.zone(for: host, in: try await listZones()), let account = zone.account?.id else {
            throw CloudflareReconnectError.noDomain(host)
        }
        let stamp = Int(now().timeIntervalSince1970)
        let minted: CloudflareMintedToken
        do {
            minted = try await mint("bordo-agent-\(host)-\(stamp)", zone.id, account)
        } catch CloudflareAPIError.sensitiveScopeMissing {
            throw CloudflareReconnectError.permissionDeclined
        }
        try await sendToken(minted.value)
    }

    /// The zone that owns host: the longest domain name that host ends with.
    static func zone(for host: String, in zones: [CloudflareZone]) -> CloudflareZone? {
        zones.filter { host == $0.name.lowercased() || host.hasSuffix("." + $0.name.lowercased()) }
            .max { $0.name.count < $1.name.count }
    }
}

@MainActor
final class CloudflareReconnectModel: ObservableObject {
    enum Phase: Equatable {
        case loading
        case connected(source: String)
        case notConnected
        case working
        case failed(String)
        /// An older agent without the endpoint: it has to be updated first.
        case unsupported
    }

    @Published private(set) var phase: Phase = .loading
    private let api: any CloudflareReconnectAPI
    private let makeReconnector: @MainActor (any CloudflareReconnectAPI) -> CloudflareReconnector
    private let sleep: @Sendable (TimeInterval) async -> Void
    private var hostname = ""

    init(api: any CloudflareReconnectAPI, makeReconnector: @escaping @MainActor (any CloudflareReconnectAPI) -> CloudflareReconnector = CloudflareReconnectModel.live,
         sleep: @escaping @Sendable (TimeInterval) async -> Void = { try? await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) }) {
        self.api = api
        self.makeReconnector = makeReconnector
        self.sleep = sleep
    }

    /// The wiring the app uses: the Keychain token store, the system sign-in sheet and the real Cloudflare API.
    static func live(_ api: any CloudflareReconnectAPI) -> CloudflareReconnector {
        let session = CloudflareSession(oauth: CloudflareOAuth(), store: KeychainCloudflareTokenStore())
        let presenter = SystemCloudflareWebAuthPresenter()
        let cf = CloudflareAPI(accessToken: { try await session.accessToken() })
        return CloudflareReconnector(
            signIn: { try await session.signIn(presenter: presenter) },
            listZones: { try await cf.listZones() },
            mint: { try await cf.mintAgentToken(name: $0, zoneID: $1, accountID: $2) },
            sendToken: { try await api.cloudflareSendToken($0) })
    }

    func load() async {
        // A 404 can come from the tunnel while the agent restarts, not only from an old agent. Look a
        // couple more times before telling the person to update.
        for attempt in 0..<3 {
            do {
                let s = try await api.cloudflareStatus()
                hostname = s.hostname
                phase = s.connected ? .connected(source: s.source) : .notConnected
            } catch let e as AgentError where e.status == 404 {
                if attempt < 2 { await sleep(2); continue }
                phase = .unsupported
            } catch {
                phase = .failed(error.localizedDescription)
            }
            return
        }
    }

    /// `fallbackHost` is the address the app uses for the server, used when the server did not say its domain.
    func reconnect(fallbackHost: String?) async {
        phase = .working
        do {
            try await makeReconnector(api).run(hostname: hostname.isEmpty ? (fallbackHost ?? "") : hostname)
            await load()
        } catch is OAuthCancelled {
            await load()
        } catch {
            phase = .failed((error as? LocalizedError)?.errorDescription ?? error.localizedDescription)
        }
    }
}

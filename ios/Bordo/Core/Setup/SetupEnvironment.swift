import Foundation

/// Everything the setup and removal logic touches, injectable for tests.
struct SetupEnvironment {
    struct Timing {
        var healthTimeout: TimeInterval = 12 * 60
        var healthPollInterval: TimeInterval = 5
        var firewallDeleteAttempts = 24
        var firewallDeleteInterval: TimeInterval = 5
    }

    var transport: HTTPTransport = URLSessionTransport()
    var oauth: CloudflareOAuth
    var cloudflareTokens: CloudflareTokenStore = KeychainCloudflareTokenStore()
    var secrets: SetupSecretStore = KeychainSetupSecretStore()
    var states: SetupStateStore = FileSetupStateStore()
    var presenter: any CloudflareWebAuthPresenter
    var profiles: any SetupProfileSink
    var script: () throws -> Data = { try FirstBootScript.load() }
    /// Pin for the bordo CLI the server installs; empty means latest.
    var cliVersion = ""
    var deviceName: String
    var now: @Sendable () -> Date = { Date() }
    var sleep: @Sendable (TimeInterval) async throws -> Void = { try await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) }
    var random: (Int) throws -> [UInt8] = BootCode.secureRandom
    var serverTypes = [HetznerClient.defaultServerType]
    var locations = HetznerClient.fallbackLocations
    var timing = Timing()

    /// The wiring the app uses: real transports, Keychain, file state, the system sign-in sheet.
    @MainActor
    static func live(profiles: any SetupProfileSink, deviceName: String, cliVersion: String = "") -> SetupEnvironment {
        SetupEnvironment(oauth: CloudflareOAuth(), presenter: SystemCloudflareWebAuthPresenter(),
                         profiles: profiles, cliVersion: cliVersion, deviceName: deviceName)
    }
}

enum SetupError: Error, Equatable {
    case healthTimeout
    case foreignServer(String)
    case foreignFirewall(String)
    case missingSecret(String)
    case notSetUpByApp
}

/// Turns any error into what the UI shows. Secrets are scrubbed from every string.
struct SetupFailureMapper {
    var scrubber: SecretScrubber

    /// `needsCloudflareSignIn` is true when the only fix is to sign in again.
    func map(_ error: Error) -> (failure: SetupFailure, needsCloudflareSignIn: Bool) {
        func f(_ title: String, _ message: String, retry: Bool, reauth: Bool = false) -> (SetupFailure, Bool) {
            (SetupFailure(title: title, message: scrubber.scrub(message), canRetry: retry), reauth)
        }
        switch error {
        case let e as HetznerError:
            return f("Hetzner problem", e.localizedDescription, retry: e.isTransient)
        case CloudflareAPIError.unauthorized, CloudflareSessionError.signInRequired:
            return f("Cloudflare sign-in expired", "Cloudflare needs you to sign in again. Tap Retry to sign in and continue.", retry: true, reauth: true)
        case CloudflareAPIError.dnsRecordNotOwned(let name):
            return f("Address already in use", "\(name) already points somewhere else in your Cloudflare account. Pick a different name.", retry: false)
        case CloudflareAPIError.api(let status, let messages):
            let detail = messages.isEmpty ? "HTTP \(status)" : messages.joined(separator: "; ")
            return f("Cloudflare problem", "Cloudflare said: \(detail)", retry: status >= 500 || status == 429)
        case CloudflareAPIError.sensitiveScopeMissing:
            return f("Cloudflare permission missing", "Cloudflare did not allow creating the server's access token.", retry: false)
        case let e as PairingError:
            return f("Pairing failed", e.localizedDescription, retry: e.isRetryable)
        case let e as UserDataError:
            switch e {
            case .scriptMissing: return f("App problem", "The app is missing its server setup script. Update the app and try again.", retry: false)
            case .tooLarge: return f("App problem", "The server setup data is too large.", retry: false)
            }
        case SetupError.healthTimeout:
            return f("The server did not come up", "Your server was created but Bordo did not start answering in time. Retry to keep waiting, or cancel to remove it.", retry: true)
        case SetupError.foreignServer(let n):
            return f("Name already used", "A server named \(n) already exists in your Hetzner project and was not created by this app.", retry: false)
        case SetupError.foreignFirewall(let n):
            return f("Name already used", "A firewall named \(n) already exists in your Hetzner project and was not created by this app.", retry: false)
        case SetupError.missingSecret(let what):
            return f("Missing \(what)", "The app no longer has the \(what). Cancel and start again.", retry: false)
        case SetupError.notSetUpByApp:
            return f("Cannot remove this server", "This server was not created by the in-app setup, so Bordo cannot remove it from here.", retry: false)
        case is URLError:
            return f("No connection", "Check your internet connection and try again.", retry: true)
        case let e as CloudflareOAuthError:
            switch e {
            case .provider(let err, _): return f("Cloudflare sign-in failed", "Cloudflare reported: \(err).", retry: true)
            default: return f("Cloudflare sign-in failed", "The sign-in could not be completed. Try again.", retry: true)
            }
        default:
            return f("Something went wrong", "An unexpected error stopped setup. Try again.", retry: true)
        }
    }
}

// MARK: - Cleanup

/// Deletes what a setup created, newest first, tolerating anything already gone. Looks resources up
/// by name when an id was never recorded (the app was killed between creating and saving).
@MainActor
struct SetupCleaner {
    var env: SetupEnvironment
    var hetzner: HetznerClient
    var cloudflare: CloudflareAPI
    var progress: (SetupProgress) -> Void = { _ in }

    func run(_ state: SetupState) async throws {
        // 1. Server
        progress(SetupProgress(label: "Deleting the server", fraction: 0.1))
        var serverID = state.serverID
        if serverID == nil, let s = try await hetzner.findServer(name: state.serverName),
           s.labels[HetznerClient.managedByKey] == HetznerClient.managedByValue {
            serverID = s.id
        }
        if let id = serverID { try await hetzner.deleteServer(id: id) }

        // 2. Firewall (it stays "in use" until the server is really gone)
        progress(SetupProgress(label: "Deleting the firewall", fraction: 0.35))
        var fwID = state.firewallID
        if fwID == nil, let fw = try await hetzner.findFirewall(name: state.firewallName),
           fw.labels[HetznerClient.managedByKey] == HetznerClient.managedByValue {
            fwID = fw.id
        }
        if let id = fwID {
            var attempt = 0
            while true {
                do { try await hetzner.deleteFirewall(id: id); break } catch let e as HetznerError where e.isTransient {
                    attempt += 1
                    if attempt >= env.timing.firewallDeleteAttempts { throw e }
                    try await env.sleep(env.timing.firewallDeleteInterval)
                }
            }
        }

        // 3. Tunnel and its DNS record
        progress(SetupProgress(label: "Removing the Cloudflare address", fraction: 0.65))
        var tunnelID = state.tunnelID
        if tunnelID == nil { tunnelID = try await cloudflare.findTunnel(accountID: state.accountID, name: state.serverName)?.id }
        if let id = tunnelID {
            try await cloudflare.removeTunnel(accountID: state.accountID, tunnelID: id, zoneID: state.zoneID, hostname: state.hostname)
        }

        // 4. The agent's Cloudflare token (needs the sensitive scope; a miss here is not fatal)
        progress(SetupProgress(label: "Revoking access", fraction: 0.85))
        if let id = state.agentTokenID { try? await cloudflare.deleteUserToken(id: id) }
    }

    /// Forget everything local about this setup.
    func forget(_ state: SetupState) {
        let scope = state.id.uuidString
        for k in [SetupSecretKey.llmKey, .pairCode, .agentToken] { env.secrets.set(nil, k, scope: scope) }
        if let p = state.profileID { env.profiles.deleteProfile(id: p) }
        env.states.remove(id: state.id)
    }
}

import Foundation
import UIKit

/// Drives "set up a Bordo server from the phone alone": Cloudflare sign-in, a Hetzner server created
/// with a cloud-config that installs everything, then pairing this phone. Every provisioning step
/// is idempotent and recorded in `SetupStateStore`, so after a kill the next `retry()` (or a new
/// coordinator, which starts in a retryable failure) carries on instead of creating things twice.
@MainActor
final class ServerSetupCoordinator: ObservableObject, ServerSetupModel {
    @Published private(set) var step: SetupStep = .welcome
    @Published private(set) var hostnamePreview: String?
    /// A non-fatal heads-up for the current screen (for example: the agent token was skipped).
    @Published private(set) var notice: String?
    /// Why the last input (subdomain, token, key) was refused; cleared when a new one is accepted.
    @Published private(set) var inputError: String?
    /// The Hetzner-step choice: give the server the Hetzner token so the agent can add machines.
    @Published private(set) var allowMachines = true

    private let env: SetupEnvironment
    private let session: CloudflareSession
    private let cloudflare: CloudflareAPI

    private var zone: SetupZone?
    private var subdomain = ""
    /// nil when the token response did not say which scopes were granted.
    private var sensitiveGranted: Bool?
    private var state: SetupState?
    private var runTask: Task<Void, Never>?
    private var retryAction: (@MainActor () async -> Void)?
    private var needsCloudflareSignIn = false
    private var secretsToScrub: [String] = []
    /// The new server's address and this phone's token, kept in memory for the model login only.
    private var paired: (url: URL, token: String)?

    init(environment: SetupEnvironment) {
        env = environment
        let session = CloudflareSession(oauth: environment.oauth, store: environment.cloudflareTokens, now: environment.now)
        self.session = session
        cloudflare = CloudflareAPI(transport: environment.transport, accessToken: { try await session.accessToken() })
        if let s = environment.states.unfinished() {
            state = s
            hostnamePreview = s.hostname
            allowMachines = s.allowMachines
            retryAction = { [unowned self] in await self.resumeProvisioning() }
            step = .failed(SetupFailure(
                title: "Setup was interrupted",
                message: "Your server setup did not finish. Continue where it stopped, or cancel to remove what was created.",
                canRetry: true))
        }
    }

    // MARK: Early steps

    func start() {
        guard step == .welcome else { return }
        step = .cloudflareSignIn
    }

    func signInWithCloudflare() async {
        notice = nil
        retryAction = { [unowned self] in self.step = .cloudflareSignIn; await self.signInWithCloudflare() }
        do {
            let token = try await session.signIn(presenter: env.presenter)
            sensitiveGranted = token.scope.isEmpty ? nil : token.hasScope(CloudflareOAuth.sensitiveScope)
            needsCloudflareSignIn = false
            let zones = try await cloudflare.listZones()
                .compactMap { z in z.account.map { SetupZone(id: z.id, name: z.name, accountID: $0.id) } }
                .sorted { $0.name < $1.name }
            guard !zones.isEmpty else {
                step = .failed(SetupFailure(title: "No domains found",
                                            message: "This Cloudflare account has no active domain. Add a domain to Cloudflare first, then try again.",
                                            canRetry: true))
                return
            }
            if sensitiveGranted == false {
                notice = "You left out the permission to create the server's own Cloudflare token. Setup works, but the server will not be able to manage its DNS and tunnel by itself."
            }
            step = .chooseDomain(zones: zones)
        } catch is OAuthCancelled {
            notice = "Sign-in was cancelled."
            step = .cloudflareSignIn
        } catch {
            fail(error)
        }
    }

    func chooseDomain(_ zone: SetupZone, subdomain: String) {
        let sub = subdomain.trimmed.lowercased()
        guard Self.isValidSubdomain(sub) else {
            inputError = "Use letters, numbers and dashes only, for example \"agent\"."
            return
        }
        let host = "\(sub).\(zone.name.lowercased())"
        guard host.count <= HetznerClient.maxLabelValue else {
            inputError = "That address is too long. Use a shorter name."
            return
        }
        inputError = nil
        self.zone = zone
        self.subdomain = sub
        hostnamePreview = host
        step = .hetznerToken
    }

    static func isValidSubdomain(_ s: String) -> Bool {
        s.range(of: "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$", options: .regularExpression) != nil
    }

    func setAllowMachines(_ on: Bool) { allowMachines = on }

    func submitHetznerToken(_ token: String) async {
        let t = token.trimmed
        guard !t.isEmpty else { inputError = "Paste your Hetzner token."; return }
        do {
            try await HetznerClient(transport: env.transport, token: t).validateToken()
            env.secrets.set(t, .hetznerToken, scope: nil)
            inputError = nil
        } catch let e as HetznerError {
            inputError = e.localizedDescription
            return
        } catch {
            inputError = "Could not reach Hetzner. Check your connection and try again."
            return
        }
        // No model question here: creating the server is the slow part, so it starts now. The model
        // is connected on the last screen, once the server is up (see `modelLogin()`).
        await beginProvisioning()
    }

    private func beginProvisioning() async {
        guard let zone, let host = hostnamePreview, env.secrets.get(.hetznerToken, scope: nil) != nil else {
            fail(SetupError.missingSecret("setup details")); return
        }
        do {
            var s = SetupState(hostname: host, subdomain: subdomain, zoneID: zone.id, zoneName: zone.name,
                               accountID: zone.accountID, serverName: Self.serverName(for: host), llmProvider: "")
            let scope = s.id.uuidString
            env.secrets.set(try BootCode.generate(random: env.random).code, .pairCode, scope: scope)
            s.agentTokenSkipped = sensitiveGranted == false
            s.allowMachines = allowMachines
            env.states.save(s)
            state = s
            inputError = nil
        } catch {
            fail(error); return
        }
        await resumeProvisioning()
    }

    /// Hetzner names must be hostname-safe; the label rules cap values at 63 characters.
    static func serverName(for hostname: String) -> String {
        let flat = hostname.lowercased().map { $0.isLetter || $0.isNumber ? String($0) : "-" }.joined()
        return String(("bordo-" + flat).prefix(60)).trimmingCharacters(in: CharacterSet(charactersIn: "-"))
    }

    // MARK: Retry / cancel

    func retry() async {
        if let a = retryAction { await a() } else if state != nil { await resumeProvisioning() }
    }

    func cancel() async {
        runTask?.cancel()
        await runTask?.value
        runTask = nil
        guard let s = state else { reset(); return }
        await cleanUp(s)
    }

    private func cleanUp(_ s: SetupState) async {
        retryAction = { [unowned self] in await self.cleanUp(s) }
        guard let token = env.secrets.get(.hetznerToken, scope: nil) else {
            // Nothing could have been created without it.
            env.states.remove(id: s.id)
            reset(); return
        }
        secretsToScrub = [token]
        let cleaner = SetupCleaner(
            env: env, hetzner: HetznerClient(transport: env.transport, token: token), cloudflare: cloudflare,
            progress: { [weak self] p in self?.step = .provisioning(SetupProgress(label: p.label, fraction: 1 - p.fraction)) })
        do {
            try await cleaner.run(s)
            cleaner.forget(s)
            reset()
        } catch {
            fail(error, title: "Could not remove everything")
        }
    }

    private func reset() {
        env.secrets.set(nil, .hetznerToken, scope: nil)
        env.cloudflareTokens.clear()
        state = nil
        zone = nil
        subdomain = ""
        hostnamePreview = nil
        notice = nil
        inputError = nil
        retryAction = nil
        step = .welcome
    }

    // MARK: Provisioning

    private func resumeProvisioning() async {
        retryAction = { [unowned self] in await self.resumeProvisioning() }
        guard state != nil else { return }
        runTask?.cancel()
        let task = Task { @MainActor in await self.provision() }
        runTask = task
        await task.value
    }

    private func progress(_ label: String, _ fraction: Double) {
        step = .provisioning(SetupProgress(label: label, fraction: min(max(fraction, 0), 1)))
    }

    private func persist(_ mutate: (inout SetupState) -> Void) {
        guard var s = state else { return }
        mutate(&s)
        state = s
        env.states.save(s)
    }

    private func provision() async {
        do {
            try await runStages()
        } catch is CancellationError {
            return
        } catch {
            if Task.isCancelled { return }
            fail(error)
        }
    }

    private func runStages() async throws {
        guard var s = state else { return }
        let scope = s.id.uuidString
        guard let hToken = env.secrets.get(.hetznerToken, scope: nil) else { throw SetupError.missingSecret("Hetzner token") }
        guard let code = env.secrets.get(.pairCode, scope: scope) else {
            throw SetupError.missingSecret("setup details")
        }
        secretsToScrub = [hToken, code]
        let hetzner = HetznerClient(transport: env.transport, token: hToken)

        if needsCloudflareSignIn {
            progress("Signing in to Cloudflare", 0.02)
            let t = try await session.signIn(presenter: env.presenter)
            sensitiveGranted = t.scope.isEmpty ? nil : t.hasScope(CloudflareOAuth.sensitiveScope)
            needsCloudflareSignIn = false
        }

        // A server that was deleted behind our back is created again.
        if let id = s.serverID, s.stage < .healthy, try await hetzner.getServer(id: id) == nil {
            persist { $0.serverID = nil; $0.serverCreatedAt = nil; $0.stage = .firewallReady }
            s = state!
        }

        if s.serverID == nil {
            try await createCloudResources(hetzner: hetzner, code: code, hcloudToken: hToken)
            s = state!
        }

        if s.stage < .healthy {
            try await waitUntilHealthy(s)
            persist { $0.stage = .healthy }
        }

        let device: PairedDevice
        progress("Pairing this phone", 0.93)
        device = try await PairingClient(transport: env.transport).complete(baseURL: state!.baseURL, code: code, deviceName: env.deviceName)
        secretsToScrub.append(device.token)

        progress("Saving your server", 0.98)
        try Task.checkCancellation()
        var profile = ServerProfile()
        profile.id = state!.profileID ?? UUID()
        profile.transport = .https
        profile.url = state!.baseURL.absoluteString
        profile.name = state!.hostname
        var secrets = ServerSecrets()
        secrets.agentToken = device.token
        env.profiles.saveProfile(profile, secrets: secrets)
        persist { $0.profileID = profile.id; $0.stage = .complete }
        paired = (state!.baseURL, device.token)
        for k in [SetupSecretKey.llmKey, .pairCode, .agentToken] { env.secrets.set(nil, k, scope: scope) }
        step = .done(serverName: state!.hostname)
    }

    /// Tunnel, agent token, firewall and server, each skipped when already done.
    private func createCloudResources(hetzner: HetznerClient, code: String, hcloudToken: String) async throws {
        guard let s0 = state else { return }
        let scope = s0.id.uuidString

        progress("Creating your private address", 0.05)
        // Always re-run (it is idempotent): the connector token is never stored, so a resume
        // before the server exists has to fetch it again.
        let tunnel = try await cloudflare.ensureTunnel(accountID: s0.accountID, zoneID: s0.zoneID, name: s0.serverName,
                                                       hostname: s0.hostname, service: "http://bordo-agent:7402")
        secretsToScrub.append(tunnel.connectorToken)
        persist { $0.tunnelID = tunnel.tunnelID; $0.stage = max($0.stage, .tunnelReady) }

        progress("Creating the server's access", 0.12)
        var agentToken = env.secrets.get(.agentToken, scope: scope) ?? ""
        if agentToken.isEmpty && !state!.agentTokenSkipped && state!.agentTokenID == nil {
            if sensitiveGranted == false {
                persist { $0.agentTokenSkipped = true }
            } else {
                do {
                    let m = try await cloudflare.mintAgentToken(name: "bordo-agent-\(s0.serverName)", zoneID: s0.zoneID, accountID: s0.accountID)
                    agentToken = m.value
                    env.secrets.set(m.value, .agentToken, scope: scope)
                    persist { $0.agentTokenID = m.id }
                } catch CloudflareAPIError.sensitiveScopeMissing {
                    persist { $0.agentTokenSkipped = true }
                }
            }
        }
        if state!.agentTokenSkipped && notice == nil {
            notice = "The server's own Cloudflare token was skipped because that permission was not granted. The server runs fine, but it cannot manage its DNS and tunnel by itself."
        }
        secretsToScrub.append(agentToken)
        persist { $0.stage = max($0.stage, .agentTokenReady) }

        progress("Locking down the firewall", 0.18)
        if state!.firewallID == nil {
            let name = state!.firewallName
            if let fw = try await hetzner.findFirewall(name: name) {
                guard fw.labels[HetznerClient.managedByKey] == HetznerClient.managedByValue else { throw SetupError.foreignFirewall(name) }
                persist { $0.firewallID = fw.id }
            } else {
                let fw = try await hetzner.createFirewall(name: name, labels: HetznerClient.ownLabels(serverName: s0.serverName))
                persist { $0.firewallID = fw.id }
            }
        }
        persist { $0.stage = max($0.stage, .firewallReady) }

        progress("Creating server", 0.22)
        let name = s0.serverName
        if let existing = try await hetzner.findServer(name: name) {
            guard existing.labels[HetznerClient.managedByKey] == HetznerClient.managedByValue else { throw SetupError.foreignServer(name) }
            persist { $0.serverID = existing.id; $0.serverCreatedAt = $0.serverCreatedAt ?? env.now(); $0.stage = .serverCreated }
            return
        }
        let boot = BootConfig(hostname: s0.hostname, tunnelToken: tunnel.connectorToken, pairHash: BootCode.hash(code),
                              llmProvider: "", llmKey: "", cloudflareAPIToken: agentToken,
                              hcloudToken: s0.allowMachines ? hcloudToken : "",
                              cliVersion: env.cliVersion)
        let userData = try UserDataBuilder.build(boot, script: try env.script())
        var labels = HetznerClient.ownLabels(serverName: name)
        labels["bordo-cf-tunnel"] = tunnel.tunnelID
        labels["bordo-cf-host"] = s0.hostname
        labels["bordo-cf-account"] = s0.accountID
        labels["bordo-cf-zone"] = s0.zoneID

        var lastUnavailable: HetznerError?
        let preferred = state!.location
        let locations = ([preferred].compactMap { $0 } + env.locations).reduce(into: [String]()) { if !$0.contains($1) { $0.append($1) } }
        for loc in locations {
            for type in env.serverTypes {
                try Task.checkCancellation()
                do {
                    let srv = try await hetzner.createServer(HetznerServerSpec(
                        name: name, serverType: type, location: loc, userData: userData,
                        firewallID: state!.firewallID!, labels: labels))
                    persist {
                        $0.serverID = srv.id; $0.serverType = type; $0.location = loc
                        $0.serverCreatedAt = env.now(); $0.stage = .serverCreated
                    }
                    return
                } catch let e as HetznerError {
                    if case .unavailable = e { lastUnavailable = e; continue }
                    throw e
                }
            }
        }
        throw lastUnavailable ?? HetznerError.unavailable("no location")
    }

    private func waitUntilHealthy(_ s: SetupState) async throws {
        let probe = HealthProbe(transport: env.transport)
        let created = s.serverCreatedAt ?? env.now()
        let timeout = env.timing.healthTimeout
        // The patience is counted in the time this loop actually waited, not the wall clock. A locked
        // phone suspends the app; the clock then runs on, and the first check after waking can fail
        // while the network comes back. Measured on the wall clock that read as "ran out of time" for a
        // server that was already up.
        var waited: TimeInterval = 0
        while true {
            try Task.checkCancellation()
            let elapsed = max(env.now().timeIntervalSince(created), 0)
            progress(Self.bootLabel(elapsed: elapsed), 0.25 + 0.65 * min(max(elapsed, waited) / timeout, 1))
            if await probe.isUp(baseURL: s.baseURL) { return }
            if waited >= timeout {
                // A few last tries before giving up.
                for _ in 0..<3 {
                    try await env.sleep(env.timing.healthPollInterval)
                    if await probe.isUp(baseURL: s.baseURL) { return }
                }
                throw SetupError.healthTimeout
            }
            try await env.sleep(env.timing.healthPollInterval)
            waited += env.timing.healthPollInterval
        }
    }

    /// A model login for the server that was just created, for the last screen. Nil before pairing.
    func modelLogin() -> ModelLoginModel? {
        guard let paired else { return nil }
        let api = env.makeModelAPI(paired.url, paired.token)
        return ModelLoginModel(api: api, open: { UIApplication.shared.open($0) })
    }

    /// There is no real signal from the server while it boots, so the label follows typical timing.
    static func bootLabel(elapsed: TimeInterval) -> String {
        switch elapsed {
        case ..<40: return "Starting the server"
        case ..<150: return "Installing Docker"
        case ..<600: return "Starting Bordo"
        default: return "Still starting. The first start can take a while"
        }
    }

    // MARK: Failure

    private func fail(_ error: Error, title: String? = nil) {
        let (f, reauth) = SetupFailureMapper(scrubber: SecretScrubber(secrets: secretsToScrub)).map(error)
        if reauth { needsCloudflareSignIn = true }
        var failure = f
        if let title { failure.title = title }
        step = .failed(failure)
    }
}

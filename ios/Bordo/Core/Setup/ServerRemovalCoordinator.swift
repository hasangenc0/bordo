import Foundation

/// Takes a server made by the in-app setup apart again: server, firewall, tunnel and DNS record,
/// the agent's Cloudflare token, and finally the paired profile on this phone.
@MainActor
final class ServerRemovalCoordinator: ObservableObject, ServerRemovalModel {
    @Published private(set) var step: RemovalStep = .confirm

    /// Asked for when the Hetzner token is no longer in the Keychain. Returns nil if the user gives up.
    var requestHetznerToken: (@MainActor () async -> String?)?
    /// Asked for when there is no Cloudflare sign-in. Returns true once signed in.
    var requestCloudflareSignIn: (@MainActor () async -> Bool)?

    private let env: SetupEnvironment
    private let profileID: UUID
    private let session: CloudflareSession

    init(profileID: UUID, environment: SetupEnvironment) {
        self.profileID = profileID
        env = environment
        session = CloudflareSession(oauth: environment.oauth, store: environment.cloudflareTokens, now: environment.now)
    }

    func remove() async {
        guard let state = env.states.state(profileID: profileID) else {
            step = .failed(SetupFailure(title: "Cannot remove this server",
                                        message: "This server was not created by the in-app setup, so Bordo cannot remove it from here.",
                                        canRetry: false))
            return
        }
        step = .removing(SetupProgress(label: "Getting ready", fraction: 0.02))

        var hToken = env.secrets.get(.hetznerToken, scope: nil)
        if hToken == nil, let ask = requestHetznerToken, let t = await ask() {
            let token = t.trimmed
            do {
                try await HetznerClient(transport: env.transport, token: token).validateToken()
                env.secrets.set(token, .hetznerToken, scope: nil)
                hToken = token
            } catch {
                fail(error, secrets: [token]); return
            }
        }
        guard let hetznerToken = hToken else {
            step = .failed(SetupFailure(title: "Hetzner token needed",
                                        message: "Paste your Hetzner token to delete the server.", canRetry: true))
            return
        }
        if !(await session.hasToken) {
            let ok = await requestCloudflareSignIn?() ?? false
            if !ok {
                step = .failed(SetupFailure(title: "Cloudflare sign-in needed",
                                            message: "Sign in to Cloudflare to remove the server's address.", canRetry: true))
                return
            }
        }

        let session = self.session
        let cleaner = SetupCleaner(
            env: env, hetzner: HetznerClient(transport: env.transport, token: hetznerToken),
            cloudflare: CloudflareAPI(transport: env.transport, accessToken: { try await session.accessToken() }),
            progress: { [weak self] p in self?.step = .removing(p) })
        do {
            try await cleaner.run(state)
            cleaner.forget(state)
            step = .done
        } catch {
            fail(error, secrets: [hetznerToken])
        }
    }

    /// Drops this phone's record of the server and its saved secrets. Nothing in the cloud is touched,
    /// so the caller says so plainly before offering it.
    func forgetOnThisPhone() {
        guard let state = env.states.state(profileID: profileID) else { return }
        let scope = state.id.uuidString
        for k in [SetupSecretKey.llmKey, .pairCode, .agentToken] { env.secrets.set(nil, k, scope: scope) }
        env.states.remove(id: state.id)
    }

    private func fail(_ error: Error, secrets: [String]) {
        let (f, _) = SetupFailureMapper(scrubber: SecretScrubber(secrets: secrets)).map(error)
        step = .failed(SetupFailure(title: f.title, message: f.message, canRetry: true))
    }
}

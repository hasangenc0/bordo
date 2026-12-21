import Foundation
import SwiftUI

/// Owns the SSH tunnel and the `AgentClient` that rides on it. Views observe `state`;
/// everything else reads `client` once connected.
@MainActor
final class ConnectionManager: ObservableObject {
    enum State: Equatable {
        case disconnected
        case connecting(String)
        case connected
        case failed(String)
    }

    /// A first-time host key that needs the user's explicit approval.
    struct TrustRequest: Identifiable {
        let id = UUID()
        let profile: ServerProfile
        let fingerprint: String
        let openSSH: String
    }

    @Published private(set) var state: State = .disconnected
    @Published private(set) var profile: ServerProfile?
    @Published private(set) var client: AgentClient?
    @Published var trustRequest: TrustRequest?
    /// True while the tunnel is being rebuilt behind a screen that stays up (after the phone slept).
    @Published private(set) var reconnecting = false

    private let tunnel = SSHTunnel()
    private var attempt = 0

    init() {
        tunnel.onDisconnect = { [weak self] in
            Task { @MainActor in self?.tunnelDropped() }
        }
    }

    func connect(_ profile: ServerProfile) async {
        attempt += 1
        let mine = attempt
        self.profile = profile
        client = nil
        let secrets = ServerSecrets.load(profile.id)
        if profile.transport == .https {
            await tunnel.stop() // a tunnel left over from another server
            await connectHTTPS(profile, secrets: secrets, attempt: mine)
            return
        }
        state = .connecting("Opening SSH to \(profile.host)…")
        do {
            let port = try await tunnel.start(profile: profile, secrets: secrets)
            guard mine == attempt else { return }
            state = .connecting("Reaching the agent…")
            let c = AgentClient(port: port, token: secrets.agentToken)
            // /healthz is unauthenticated; /chats proves the token is accepted.
            try await c.send("/healthz")
            try await c.send("/chats")
            guard mine == attempt else { return }
            client = c
            state = .connected
        } catch {
            guard mine == attempt else { return }
            await tunnel.stop()
            if let issue = error as? HostKeyIssue, case .unknown(let openSSH, let fp) = issue {
                trustRequest = TrustRequest(profile: profile, fingerprint: fp, openSSH: openSSH)
                state = .disconnected
            } else if let e = error as? AgentError, e.status == 401 {
                let t = secrets.agentToken
                let sent = t.isEmpty ? "no token" : "a token ending …\(t.suffix(4)) (\(t.count) chars)"
                state = .failed("The agent rejected the token. The app sent \(sent). Compare it with BORDO_AGENT_TOKEN in the server's deploy .env.")
            } else {
                state = .failed(Self.describe(error, profile: profile))
            }
        }
    }

    /// An agent published behind Cloudflare Access: no tunnel, just https with the service-token headers.
    private func connectHTTPS(_ profile: ServerProfile, secrets: ServerSecrets, attempt mine: Int) async {
        guard let base = profile.baseURL else {
            state = .failed("The server address must start with https://")
            return
        }
        state = .connecting("Reaching \(base.host ?? "the agent")…")
        let c = AgentClient(baseURL: base, token: secrets.agentToken, extraHeaders: secrets.accessHeaders)
        do {
            try await c.send("/healthz")
            try await c.send("/chats")
            guard mine == attempt else { return }
            client = c
            state = .connected
        } catch {
            guard mine == attempt else { return }
            if let e = error as? AgentError, e.status == 401 {
                state = .failed("The agent rejected the token. Check the agent token for this server.")
            } else {
                state = .failed(Self.describe(error, profile: profile))
            }
        }
    }

    func trust(_ req: TrustRequest) async {
        HostKeyStore.trust(req.profile.hostKeyID, openSSH: req.openSSH)
        trustRequest = nil
        await connect(req.profile)
    }

    func disconnect() async {
        attempt += 1
        client = nil
        state = .disconnected
        await tunnel.stop()
    }

    /// Rebuilds the SSH tunnel if iOS suspended the app long enough for its socket to die. The
    /// screen stays where it is and the same client is pointed at the new tunnel, so the open chat
    /// and the chat list are not thrown away; only a tunnel that cannot be rebuilt shows an error.
    func resumeIfNeeded() async {
        guard let profile, state == .connected, client != nil else {
            if let profile, isFailedAfterConnect { await connect(profile) }
            return
        }
        // An https agent has no tunnel to rebuild: URLSession reconnects by itself.
        if profile.transport == .ssh, !tunnel.isConnected { await reconnectInPlace(profile) }
    }

    private var isFailedAfterConnect: Bool {
        if case .failed = state { return client != nil }
        return false
    }

    private func reconnectInPlace(_ profile: ServerProfile) async {
        guard !reconnecting, let client else { return }
        reconnecting = true
        defer { reconnecting = false }
        let secrets = ServerSecrets.load(profile.id)
        var lastError: Error?
        for delay in [0, 1, 2, 4] {
            if delay > 0 { try? await Task.sleep(for: .seconds(delay)) }
            guard state == .connected else { return } // the user disconnected meanwhile
            do {
                let port = try await tunnel.start(profile: profile, secrets: secrets)
                client.retarget(port: port)
                try await client.send("/healthz")
                return
            } catch {
                lastError = error
            }
        }
        await tunnel.stop()
        state = .failed(lastError.map { Self.describe($0, profile: profile) } ?? "The SSH connection was lost.")
    }

    private func tunnelDropped() {
        // A drop while we are rebuilding the tunnel ourselves is expected; otherwise rebuild it.
        guard state == .connected, !reconnecting, let profile, profile.transport == .ssh else { return }
        Task { await reconnectInPlace(profile) }
    }

    static func describe(_ error: Error, profile: ServerProfile) -> String {
        if let e = error as? LocalizedError, let d = e.errorDescription { return d }
        let ns = error as NSError
        if profile.transport == .https, ns.domain == NSURLErrorDomain {
            return "Couldn't reach \(profile.baseURL?.host ?? profile.url). Check the address and that the phone has network access."
        }
        if ns.domain == NSPOSIXErrorDomain || ns.domain == NSURLErrorDomain {
            return "Couldn't reach \(profile.host):\(profile.sshPort). Check the address and that the phone has network access."
        }
        let text = String(describing: error)
        if text.localizedCaseInsensitiveContains("auth") {
            return "SSH login was rejected for \(profile.username)@\(profile.host). Check the key or password."
        }
        if text.localizedCaseInsensitiveContains("timeout") || text.localizedCaseInsensitiveContains("timed out") {
            return "Timed out connecting to \(profile.host):\(profile.sshPort)."
        }
        return error.localizedDescription
    }
}

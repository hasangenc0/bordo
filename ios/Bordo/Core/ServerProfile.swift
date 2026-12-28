import Foundation

/// A Bordo host, reached over an SSH tunnel or, when the agent is published behind Cloudflare Access,
/// over plain https with an Access service token (no open ports, no SSH). Non-secret fields are
/// persisted as JSON in UserDefaults; secrets are in the Keychain under `<id>.<kind>`.
struct ServerProfile: Codable, Identifiable, Hashable {
    enum Auth: String, Codable, CaseIterable, Identifiable {
        case key = "SSH key"
        case password = "Password"
        var id: String { rawValue }
    }

    enum Transport: String, Codable, CaseIterable, Identifiable {
        case ssh = "SSH"
        case https = "Cloudflare"
        var id: String { rawValue }
    }

    var id = UUID()
    var transport: Transport = .https  // new servers are web addresses; old saved profiles still decode as SSH
    /// https transport: where the agent is published, e.g. https://agent.example.com
    var url = ""
    var name = ""
    var host = ""
    var sshPort = 22
    var username = ""
    var auth: Auth = .key
    /// Port the agent listens on, on the *remote* machine (loopback side of the tunnel).
    var agentPort = 7402

    var displayName: String { name.isEmpty ? (transport == .https ? (baseURL?.host ?? url) : host) : name }
    var isComplete: Bool {
        switch transport {
        case .ssh: return !host.trimmed.isEmpty && !username.trimmed.isEmpty && (1...65535).contains(sshPort) && (1...65535).contains(agentPort)
        case .https: return baseURL != nil
        }
    }

    /// The https address with no trailing slash, only when it is a usable https URL.
    var baseURL: URL? {
        var t = url.trimmed
        while t.hasSuffix("/") { t.removeLast() }
        guard let u = URL(string: t), u.scheme?.lowercased() == "https", let h = u.host, !h.isEmpty else { return nil }
        return u
    }

    /// Host-key trust is keyed by this, so changing the port is a different trust entry.
    var hostKeyID: String { "\(host.trimmed.lowercased()):\(sshPort)" }
}

// Profiles saved by an older version have no transport or url: they decode as SSH profiles.
extension ServerProfile {
    private enum Keys: String, CodingKey { case id, transport, url, name, host, sshPort, username, auth, agentPort }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: Keys.self)
        self.init()
        id = try c.decodeIfPresent(UUID.self, forKey: .id) ?? UUID()
        transport = try c.decodeIfPresent(Transport.self, forKey: .transport) ?? .ssh
        url = try c.decodeIfPresent(String.self, forKey: .url) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        host = try c.decodeIfPresent(String.self, forKey: .host) ?? ""
        sshPort = try c.decodeIfPresent(Int.self, forKey: .sshPort) ?? 22
        username = try c.decodeIfPresent(String.self, forKey: .username) ?? ""
        auth = try c.decodeIfPresent(Auth.self, forKey: .auth) ?? .key
        agentPort = try c.decodeIfPresent(Int.self, forKey: .agentPort) ?? 7402
    }
}

/// Secrets for a profile, loaded from / saved to the Keychain.
struct ServerSecrets: Equatable {
    /// OpenSSH private key text (`-----BEGIN OPENSSH PRIVATE KEY-----`), or a `bordo-ed25519:<base64>` raw key made in-app.
    var privateKey = ""
    var passphrase = ""
    var password = ""
    var agentToken = ""
    /// Cloudflare Access service token (https transport): sent on every request so Cloudflare lets the app in.
    var accessID = ""
    var accessSecret = ""

    /// Headers that get a request past Cloudflare Access; empty unless both halves are set.
    var accessHeaders: [String: String] {
        let id = accessID.trimmed, secret = accessSecret.trimmed
        return id.isEmpty || secret.isEmpty ? [:] : ["CF-Access-Client-Id": id, "CF-Access-Client-Secret": secret]
    }

    static func load(_ id: UUID) -> ServerSecrets {
        ServerSecrets(
            privateKey: Keychain.get(account: "\(id).key") ?? "",
            passphrase: Keychain.get(account: "\(id).passphrase") ?? "",
            password: Keychain.get(account: "\(id).password") ?? "",
            agentToken: Keychain.get(account: "\(id).token") ?? "",
            accessID: Keychain.get(account: "\(id).accessid") ?? "",
            accessSecret: Keychain.get(account: "\(id).accesssecret") ?? ""
        )
    }

    func save(_ id: UUID) {
        Keychain.set(privateKey, account: "\(id).key")
        Keychain.set(passphrase, account: "\(id).passphrase")
        Keychain.set(password, account: "\(id).password")
        Keychain.set(agentToken, account: "\(id).token")
        Keychain.set(accessID, account: "\(id).accessid")
        Keychain.set(accessSecret, account: "\(id).accesssecret")
    }

    static func delete(_ id: UUID) {
        for k in ["key", "passphrase", "password", "token", "accessid", "accesssecret"] { Keychain.set(nil, account: "\(id).\(k)") }
    }
}

@MainActor
final class ProfileStore: ObservableObject {
    @Published private(set) var profiles: [ServerProfile] = []
    private let key = "bordo.profiles"

    init() {
        if let d = UserDefaults.standard.data(forKey: key),
           let p = try? JSONDecoder().decode([ServerProfile].self, from: d) { profiles = p }
    }

    func upsert(_ p: ServerProfile, secrets: ServerSecrets) {
        if let i = profiles.firstIndex(where: { $0.id == p.id }) { profiles[i] = p } else { profiles.append(p) }
        secrets.save(p.id)
        persist()
    }

    func delete(_ p: ServerProfile) {
        profiles.removeAll { $0.id == p.id }
        ServerSecrets.delete(p.id)
        HostKeyStore.forget(p.hostKeyID)
        persist()
    }

    private func persist() {
        if let d = try? JSONEncoder().encode(profiles) { UserDefaults.standard.set(d, forKey: key) }
    }
}

extension String {
    var trimmed: String { trimmingCharacters(in: .whitespacesAndNewlines) }
}

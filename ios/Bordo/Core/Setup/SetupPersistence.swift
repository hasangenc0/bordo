import Foundation

// MARK: - State record

/// How far provisioning got. Persisted after every step so a killed app resumes where it stopped.
enum SetupStage: Int, Codable, Comparable {
    case planned = 0, tunnelReady, agentTokenReady, firewallReady, serverCreated, healthy, paired, complete
    static func < (a: SetupStage, b: SetupStage) -> Bool { a.rawValue < b.rawValue }
}

/// Non-secret record of one server the app is creating or has created: ids and a step, nothing
/// else. Secrets (LLM key, pairing code, agent token) live in `SetupSecretStore`; the tunnel
/// connector token is never stored at all.
struct SetupState: Codable, Equatable, Identifiable {
    var id = UUID()
    var hostname: String
    var subdomain: String
    var zoneID: String
    var zoneName: String
    var accountID: String
    var serverName: String
    var llmProvider: String
    var stage: SetupStage = .planned
    var tunnelID: String?
    var agentTokenID: String?
    var agentTokenSkipped = false
    var firewallID: Int64?
    var serverID: Int64?
    var serverType: String?
    var location: String?
    var serverCreatedAt: Date?
    var profileID: UUID?
    /// Whether the server got the Hetzner token so the agent can add machines for apps. Saved states
    /// from before this existed decode as true (the default the user is shown).
    var allowMachines = true

    private enum CodingKeys: String, CodingKey {
        case id, hostname, subdomain, zoneID, zoneName, accountID, serverName, llmProvider, stage, tunnelID,
             agentTokenID, agentTokenSkipped, firewallID, serverID, serverType, location, serverCreatedAt,
             profileID, allowMachines
    }

    init(hostname: String, subdomain: String, zoneID: String, zoneName: String, accountID: String,
         serverName: String, llmProvider: String) {
        self.hostname = hostname; self.subdomain = subdomain; self.zoneID = zoneID; self.zoneName = zoneName
        self.accountID = accountID; self.serverName = serverName; self.llmProvider = llmProvider
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: CodingKeys.self)
        id = try c.decode(UUID.self, forKey: .id)
        hostname = try c.decode(String.self, forKey: .hostname)
        subdomain = try c.decode(String.self, forKey: .subdomain)
        zoneID = try c.decode(String.self, forKey: .zoneID)
        zoneName = try c.decode(String.self, forKey: .zoneName)
        accountID = try c.decode(String.self, forKey: .accountID)
        serverName = try c.decode(String.self, forKey: .serverName)
        llmProvider = try c.decode(String.self, forKey: .llmProvider)
        stage = try c.decodeIfPresent(SetupStage.self, forKey: .stage) ?? .planned
        tunnelID = try c.decodeIfPresent(String.self, forKey: .tunnelID)
        agentTokenID = try c.decodeIfPresent(String.self, forKey: .agentTokenID)
        agentTokenSkipped = try c.decodeIfPresent(Bool.self, forKey: .agentTokenSkipped) ?? false
        firewallID = try c.decodeIfPresent(Int64.self, forKey: .firewallID)
        serverID = try c.decodeIfPresent(Int64.self, forKey: .serverID)
        serverType = try c.decodeIfPresent(String.self, forKey: .serverType)
        location = try c.decodeIfPresent(String.self, forKey: .location)
        serverCreatedAt = try c.decodeIfPresent(Date.self, forKey: .serverCreatedAt)
        profileID = try c.decodeIfPresent(UUID.self, forKey: .profileID)
        allowMachines = try c.decodeIfPresent(Bool.self, forKey: .allowMachines) ?? true
    }

    var firewallName: String { HetznerClient.firewallName(for: serverName) }
    var baseURL: URL { URL(string: "https://\(hostname)")! }
}

protocol SetupStateStore: Sendable {
    func all() -> [SetupState]
    func save(_ state: SetupState)
    func remove(id: UUID)
}

extension SetupStateStore {
    /// The setup that has not finished, if any.
    func unfinished() -> SetupState? { all().first { $0.stage < .complete } }
    func state(profileID: UUID) -> SetupState? { all().first { $0.profileID == profileID } }
}

final class InMemorySetupStateStore: SetupStateStore, @unchecked Sendable {
    private let lock = NSLock()
    private var items: [SetupState] = []
    init(_ items: [SetupState] = []) { self.items = items }
    func all() -> [SetupState] { lock.lock(); defer { lock.unlock() }; return items }
    func save(_ s: SetupState) {
        lock.lock(); defer { lock.unlock() }
        if let i = items.firstIndex(where: { $0.id == s.id }) { items[i] = s } else { items.append(s) }
    }
    func remove(id: UUID) { lock.lock(); items.removeAll { $0.id == id }; lock.unlock() }
}

/// JSON file in Application Support, excluded from backups, readable after the first unlock.
final class FileSetupStateStore: SetupStateStore, @unchecked Sendable {
    private let url: URL
    private let lock = NSLock()

    init(url: URL? = nil) {
        if let url { self.url = url; return }
        let dir = (try? FileManager.default.url(for: .applicationSupportDirectory, in: .userDomainMask, appropriateFor: nil, create: true))
            ?? FileManager.default.temporaryDirectory
        self.url = dir.appendingPathComponent("bordo-setup-state.json")
    }

    func all() -> [SetupState] {
        lock.lock(); defer { lock.unlock() }
        return read()
    }

    func save(_ s: SetupState) {
        lock.lock(); defer { lock.unlock() }
        var items = read()
        if let i = items.firstIndex(where: { $0.id == s.id }) { items[i] = s } else { items.append(s) }
        write(items)
    }

    func remove(id: UUID) {
        lock.lock(); defer { lock.unlock() }
        write(read().filter { $0.id != id })
    }

    private func read() -> [SetupState] {
        guard let d = try? Data(contentsOf: url) else { return [] }
        let dec = JSONDecoder(); dec.dateDecodingStrategy = .iso8601
        return (try? dec.decode([SetupState].self, from: d)) ?? []
    }

    private func write(_ items: [SetupState]) {
        let enc = JSONEncoder(); enc.dateEncodingStrategy = .iso8601
        guard let d = try? enc.encode(items) else { return }
        try? d.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        var u = url
        var rv = URLResourceValues(); rv.isExcludedFromBackup = true
        try? u.setResourceValues(rv)
    }
}

// MARK: - Secrets

protocol SetupSecretStore: Sendable {
    func get(_ key: SetupSecretKey, scope: String?) -> String?
    func set(_ value: String?, _ key: SetupSecretKey, scope: String?)
}

enum SetupSecretKey: String, CaseIterable {
    case hetznerToken = "hetzner-token"
    case llmKey = "llm-key"
    case pairCode = "pair-code"
    case agentToken = "agent-token"
}

final class InMemorySetupSecretStore: SetupSecretStore, @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String: String] = [:]
    init() {}
    private func k(_ key: SetupSecretKey, _ scope: String?) -> String { key.rawValue + "|" + (scope ?? "") }
    func get(_ key: SetupSecretKey, scope: String?) -> String? { lock.lock(); defer { lock.unlock() }; return items[k(key, scope)] }
    func set(_ value: String?, _ key: SetupSecretKey, scope: String?) {
        lock.lock(); defer { lock.unlock() }
        items[k(key, scope)] = value
    }
    /// Test hook: every stored value.
    var allValues: [String] { lock.lock(); defer { lock.unlock() }; return Array(items.values) }
}

/// Keychain-backed (AfterFirstUnlockThisDeviceOnly, via `Keychain`).
struct KeychainSetupSecretStore: SetupSecretStore {
    private func account(_ key: SetupSecretKey, _ scope: String?) -> String {
        "setup.\(key.rawValue)" + (scope.map { ".\($0)" } ?? "")
    }
    func get(_ key: SetupSecretKey, scope: String?) -> String? { Keychain.get(account: account(key, scope)) }
    func set(_ value: String?, _ key: SetupSecretKey, scope: String?) { Keychain.set(value, account: account(key, scope)) }
}

// MARK: - Profiles

/// Where a finished server is saved. `ProfileStore` conforms; tests use a fake.
@MainActor protocol SetupProfileSink: AnyObject {
    func saveProfile(_ profile: ServerProfile, secrets: ServerSecrets)
    func deleteProfile(id: UUID)
}

extension ProfileStore: SetupProfileSink {
    func saveProfile(_ profile: ServerProfile, secrets: ServerSecrets) { upsert(profile, secrets: secrets) }
    func deleteProfile(id: UUID) {
        if let p = profiles.first(where: { $0.id == id }) { delete(p) }
    }
}

// MARK: - Redaction

/// Strips known secrets out of any text before it reaches the UI.
struct SecretScrubber {
    var secrets: [String]
    func scrub(_ s: String) -> String {
        secrets.filter { $0.count >= 4 }.reduce(s) { $0.replacingOccurrences(of: $1, with: "<redacted>") }
    }
}

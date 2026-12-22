import CryptoKit
import Foundation
import Security

// MARK: - Pairing code

/// The one-time code that pairs this phone with the server it is about to create. The server is
/// handed only `pairHash`; the phone keeps `code` and presents it to /pair/complete once the agent
/// is up.
struct BootCode: Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible {
    static let alphabet = Array("ABCDEFGHJKMNPQRSTUVWXYZ23456789")
    static let length = 16

    let code: String

    var pairHash: String { Self.hash(code) }
    var description: String { "BootCode(<redacted>)" }
    var debugDescription: String { description }

    init(code: String) { self.code = code }

    /// Rejection sampling: bytes at or above the largest multiple of the alphabet size are
    /// discarded, so every letter is equally likely.
    static func generate(random: (Int) throws -> [UInt8] = BootCode.secureRandom) throws -> BootCode {
        let n = alphabet.count
        let limit = (256 / n) * n
        var out = ""
        while out.count < length {
            for b in try random(length * 2) where out.count < length && Int(b) < limit {
                out.append(alphabet[Int(b) % n])
            }
        }
        return BootCode(code: out)
    }

    /// Lowercase hex SHA-256 of the code uppercased with spaces and dashes removed.
    static func hash(_ code: String) -> String {
        let normalized = code.uppercased().filter { $0 != " " && $0 != "-" }
        return SHA256.hash(data: Data(normalized.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    static func secureRandom(_ n: Int) throws -> [UInt8] {
        var b = [UInt8](repeating: 0, count: n)
        guard SecRandomCopyBytes(kSecRandomDefault, n, &b) == errSecSuccess else {
            throw CloudflareOAuthError.randomFailure
        }
        return b
    }
}

// MARK: - boot.json

/// What the server needs on first boot. `json()` is compact, keys in a fixed order, empty values
/// omitted (version always present), matching the Go side byte for byte.
struct BootConfig: Equatable, CustomStringConvertible, CustomDebugStringConvertible {
    var version = 1
    var hostname = ""
    var tunnelToken = ""
    var pairHash = ""
    var llmProvider = ""
    var llmKey = ""
    var cloudflareAPIToken = ""
    var hcloudToken = ""
    var cliVersion = ""

    var description: String { "BootConfig(<redacted>)" }
    var debugDescription: String { description }

    func json() -> String {
        var parts = ["\"version\":\(version)"]
        func add(_ key: String, _ value: String) {
            if !value.isEmpty { parts.append("\"\(key)\":\(Self.quote(value))") }
        }
        add("hostname", hostname)
        add("tunnel_token", tunnelToken)
        add("pair_hash", pairHash)
        add("llm_provider", llmProvider)
        add("llm_key", llmKey)
        add("cloudflare_api_token", cloudflareAPIToken)
        add("hcloud_token", hcloudToken)
        add("cli_version", cliVersion)
        return "{" + parts.joined(separator: ",") + "}"
    }

    /// Standard JSON string escaping as Go's encoder does it with HTML escaping off: `/ < > &`
    /// stay literal, control characters become `\uXXXX` (with the short forms Go 1.22 uses), and
    /// U+2028/U+2029 are always escaped.
    static func quote(_ s: String) -> String {
        var out = "\""
        for u in s.unicodeScalars {
            switch u {
            case "\"": out += "\\\""
            case "\\": out += "\\\\"
            case "\n": out += "\\n"
            case "\r": out += "\\r"
            case "\t": out += "\\t"
            case "\u{08}": out += "\\b"
            case "\u{0C}": out += "\\f"
            case "\u{2028}": out += "\\u2028"
            case "\u{2029}": out += "\\u2029"
            default:
                if u.value < 0x20 { out += String(format: "\\u%04x", u.value) } else { out.unicodeScalars.append(u) }
            }
        }
        return out + "\""
    }
}

// MARK: - cloud-config

enum UserDataError: Error, Equatable {
    case tooLarge(bytes: Int)
    case scriptMissing
}

enum UserDataBuilder {
    /// Hetzner rejects user data above 32 KiB.
    static let maxBytes = 32 * 1024

    /// The cloud-config the server receives. `bootJSON` and `script` travel base64-encoded, so no
    /// secret ever appears in the YAML in the clear.
    static func build(bootJSON: Data, script: Data) throws -> String {
        let yaml = """
        #cloud-config
        write_files:
          - path: /etc/bordo/boot.json
            owner: root:root
            permissions: "0600"
            encoding: b64
            content: \(bootJSON.base64EncodedString())
          - path: /usr/local/sbin/bordo-first-boot
            owner: root:root
            permissions: "0755"
            encoding: b64
            content: \(script.base64EncodedString())
        runcmd:
          - [ /usr/local/sbin/bordo-first-boot ]

        """
        let size = yaml.utf8.count
        guard size < maxBytes else { throw UserDataError.tooLarge(bytes: size) }
        return yaml
    }

    static func build(_ config: BootConfig, script: Data) throws -> String {
        try build(bootJSON: Data(config.json().utf8), script: script)
    }
}

/// The static first-boot script, shipped as a bundled resource copied from deploy/boot/first-boot.sh.
enum FirstBootScript {
    static func load(bundle: Bundle = .main) throws -> Data {
        guard let url = bundle.url(forResource: "first-boot", withExtension: "sh"),
              let d = try? Data(contentsOf: url), !d.isEmpty else { throw UserDataError.scriptMissing }
        return d
    }
}

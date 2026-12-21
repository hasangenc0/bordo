import Foundation

/// Small pure helpers behind the setup screens, kept free of UI so they can be unit tested.
enum SetupLogic {
    enum SubdomainIssue: Equatable {
        case empty, tooLong, badCharacter, edgeHyphen

        var message: String {
            switch self {
            case .empty: return "Pick a name for the address."
            case .tooLong: return "Keep it to 63 characters or fewer."
            case .badCharacter: return "Use only letters, numbers and hyphens."
            case .edgeHyphen: return "It can't start or end with a hyphen."
            }
        }
    }

    static let defaultSubdomain = "agent"

    /// Lowercased, trimmed form of what the user typed.
    static func normalizeSubdomain(_ raw: String) -> String {
        raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }

    /// nil when valid: letters, digits, hyphen, 1-63 characters, no leading/trailing hyphen.
    static func subdomainIssue(_ raw: String) -> SubdomainIssue? {
        let s = normalizeSubdomain(raw)
        if s.isEmpty { return .empty }
        if s.count > 63 { return .tooLong }
        if !s.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "-") }) { return .badCharacter }
        if s.hasPrefix("-") || s.hasSuffix("-") { return .edgeHyphen }
        return nil
    }

    /// "agent.example.com", or nil while the subdomain is invalid.
    static func hostname(subdomain: String, zone: String) -> String? {
        guard subdomainIssue(subdomain) == nil else { return nil }
        let z = zone.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !z.isEmpty else { return nil }
        return "\(normalizeSubdomain(subdomain)).\(z)"
    }

    /// Pasted tokens often carry spaces or line breaks (including ones in the middle from wrapping).
    static func sanitizeToken(_ raw: String) -> String {
        raw.components(separatedBy: .whitespacesAndNewlines).joined()
    }

    static let stepCount = 5

    /// 1-based position for the "Step n of 5" label; nil for screens that don't show one.
    static func stepNumber(_ step: SetupStep) -> Int? {
        switch step {
        case .cloudflareSignIn: return 1
        case .chooseDomain: return 2
        case .hetznerToken: return 3
        case .llmKey: return 4
        case .provisioning: return 5
        case .welcome, .done, .failed: return nil
        }
    }

    static func stepLabel(_ step: SetupStep) -> String? {
        stepNumber(step).map { "Step \($0) of \(stepCount)" }
    }

    /// A key looks pasteable when it is non-empty after sanitising.
    static func canSubmitSecret(_ raw: String) -> Bool { !sanitizeToken(raw).isEmpty }

    static func percentText(_ fraction: Double) -> String {
        "\(Int((min(max(fraction, 0), 1) * 100).rounded()))%"
    }
}

extension LLMProvider {
    var title: String {
        switch self {
        case .deepseek: return "DeepSeek"
        case .anthropic: return "Anthropic"
        }
    }

    var guidance: String {
        switch self {
        case .deepseek: return "Low cost, a good place to start. Create a key in the DeepSeek platform."
        case .anthropic: return "Higher quality, costs more. Create a key in the Anthropic console."
        }
    }

    var keyURL: URL {
        switch self {
        case .deepseek: return URL(string: "https://platform.deepseek.com/api_keys")!
        case .anthropic: return URL(string: "https://console.anthropic.com/settings/keys")!
        }
    }
}

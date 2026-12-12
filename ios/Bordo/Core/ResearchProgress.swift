import Foundation

/// Live status of a `deep_research` run. The agent reports its stage as tool-call lines named
/// "↳ deep_research: <stage>" and each sub-agent tool call as "↳ <tool> (<task>)". While a research
/// run is going those lines update one card instead of adding a row per search.
enum ResearchProgress {
    static let tool = "deep_research"
    private static let stagePrefix = "↳ deep_research:"

    /// Applies a "↳ …" tool-call line to the running research card. Returns true when it was absorbed
    /// and no row should be added.
    static func absorb(_ name: String, into messages: inout [ChatMessage]) -> Bool {
        guard name.hasPrefix("↳"),
              let i = messages.lastIndex(where: { $0.tool?.name == tool && $0.tool?.status == .running }) else { return false }
        if name.hasPrefix(stagePrefix) {
            messages[i].tool?.progress = name.dropFirst(stagePrefix.count).trimmingCharacters(in: .whitespaces)
        } else if name.hasPrefix("↳ web_search") {
            messages[i].tool?.searches += 1
        } else if name.hasPrefix("↳ http_fetch") {
            messages[i].tool?.pages += 1
        }
        return true
    }

    /// "searching 5 sub-questions · 12 searches · 8 pages read", or "" before anything happened.
    static func summary(_ t: ToolActivity) -> String {
        var parts: [String] = []
        if !t.progress.isEmpty { parts.append(t.progress) }
        if t.searches > 0 { parts.append("\(t.searches) search\(t.searches == 1 ? "" : "es")") }
        if t.pages > 0 { parts.append("\(t.pages) page\(t.pages == 1 ? "" : "s") read") }
        return parts.joined(separator: " · ")
    }
}

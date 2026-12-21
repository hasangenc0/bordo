import Foundation

/// What one assistant turn cost: sent with the `done` frame and stored with the reply.
struct TurnUsage: Equatable {
    var inputTokens = 0
    var outputTokens = 0
    var cacheReadTokens = 0
    var cacheWriteTokens = 0
    var contextTokens = 0
    var modelCalls = 0
    var toolCalls = 0
    var seconds = 0.0

    init?(json: JSON) {
        guard json.object != nil else { return nil }
        inputTokens = json["input_tokens"].double.map(Int.init) ?? 0
        outputTokens = json["output_tokens"].double.map(Int.init) ?? 0
        cacheReadTokens = json["cache_read_tokens"].double.map(Int.init) ?? 0
        cacheWriteTokens = json["cache_write_tokens"].double.map(Int.init) ?? 0
        contextTokens = json["context_tokens"].double.map(Int.init) ?? 0
        modelCalls = json["model_calls"].double.map(Int.init) ?? 0
        toolCalls = json["tool_calls"].double.map(Int.init) ?? 0
        seconds = json["seconds"].double ?? 0
    }

    /// Everything sent to the model, cached or not: what the turn read.
    var totalInput: Int { inputTokens + cacheReadTokens + cacheWriteTokens }

    /// "12.4k in · 1.2k out · 8 tool calls · 41s"
    var summary: String {
        var parts = ["\(Self.compact(totalInput)) in", "\(Self.compact(outputTokens)) out"]
        if toolCalls > 0 { parts.append("\(toolCalls) tool call\(toolCalls == 1 ? "" : "s")") }
        if seconds >= 1 { parts.append(seconds >= 90 ? "\(Int((seconds / 60).rounded())) min" : "\(Int(seconds.rounded()))s") }
        return parts.joined(separator: " · ")
    }

    /// The same numbers in full, for a long press.
    var detail: String {
        var rows = ["Input \(inputTokens.formatted()) tokens"]
        if cacheReadTokens > 0 { rows.append("Cached input \(cacheReadTokens.formatted())") }
        if cacheWriteTokens > 0 { rows.append("Cache writes \(cacheWriteTokens.formatted())") }
        rows.append("Output \(outputTokens.formatted()) tokens")
        rows.append("\(modelCalls) model call\(modelCalls == 1 ? "" : "s")")
        if contextTokens > 0 { rows.append("Context now \(contextTokens.formatted()) tokens") }
        return rows.joined(separator: "\n")
    }

    /// 12400 -> "12.4k", 1_200_000 -> "1.2M".
    static func compact(_ n: Int) -> String {
        func trim(_ d: Double) -> String { String(format: "%.1f", d).replacingOccurrences(of: ".0", with: "") }
        switch n {
        case 1_000_000...: return trim(Double(n) / 1_000_000) + "M"
        case 10_000...: return "\(Int((Double(n) / 1000).rounded()))k"
        case 1000...: return trim(Double(n) / 1000) + "k"
        default: return String(n)
        }
    }
}

/// One row of the conversation as shown: a message, or a run of quiet tool calls folded into one line.
enum ChatItem: Identifiable, Equatable {
    case message(ChatMessage)
    case tools(id: String, [ChatMessage])

    var id: String {
        switch self {
        case .message(let m): return m.id
        case .tools(let id, _): return "tools-" + id
        }
    }
}

enum ToolGrouping {
    /// A call worth folding away: reads, searches, listings. Actions that change something, and the
    /// research card with its live progress, stay visible on their own.
    static func isQuiet(_ m: ChatMessage) -> Bool {
        guard let t = m.tool else { return false }
        return !ToolCard.alwaysOpen.contains(t.name) && t.name != ResearchProgress.tool
    }

    /// Several quiet calls in a row become one line, so twenty of them do not bury the prompts and
    /// replies around them. A lone call stays as it is.
    static func items(_ messages: [ChatMessage]) -> [ChatItem] {
        var out: [ChatItem] = []
        var run: [ChatMessage] = []
        func flush() {
            if run.count == 1 { out.append(.message(run[0])) } else if run.count > 1 { out.append(.tools(id: run[0].id, run)) }
            run = []
        }
        for m in messages {
            if isQuiet(m) { run.append(m) } else { flush(); out.append(.message(m)) }
        }
        flush()
        return out
    }
}

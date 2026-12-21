import Foundation

/// What a set of turns cost, from the agent's `/usage`.
struct UsageTotals: Equatable {
    var inputTokens = 0
    var outputTokens = 0
    var cacheReadTokens = 0
    var cacheWriteTokens = 0
    var modelCalls = 0
    var toolCalls = 0
    var turns = 0
    var seconds = 0.0

    init() {}
    init(json: JSON) {
        func n(_ k: String) -> Int { json[k].double.map(Int.init) ?? 0 }
        inputTokens = n("input_tokens"); outputTokens = n("output_tokens")
        cacheReadTokens = n("cache_read_tokens"); cacheWriteTokens = n("cache_write_tokens")
        modelCalls = n("model_calls"); toolCalls = n("tool_calls"); turns = n("turns")
        seconds = json["seconds"].double ?? 0
    }

    /// Everything the model read, cached or not.
    var totalInput: Int { inputTokens + cacheReadTokens + cacheWriteTokens }
    var total: Int { totalInput + outputTokens }
    /// Share of what was read that came from the prompt cache, 0...1.
    var cachedShare: Double { totalInput > 0 ? Double(cacheReadTokens) / Double(totalInput) : 0 }
}

struct UsageHistory: Equatable {
    struct Day: Identifiable, Equatable {
        let date: Date
        let totals: UsageTotals
        var id: Date { date }
    }
    struct Chat: Identifiable, Equatable {
        let id: String
        let title: String
        let totals: UsageTotals
    }

    var periodDays = 30
    var total = UsageTotals()
    var days: [Day] = []
    var chats: [Chat] = []

    init() {}
    init(json: JSON) {
        periodDays = json["period_days"].double.map(Int.init) ?? 30
        total = UsageTotals(json: json["total"])
        let f = DateFormatter()
        f.dateFormat = "yyyy-MM-dd"; f.timeZone = TimeZone(identifier: "UTC"); f.locale = Locale(identifier: "en_US_POSIX")
        days = json["days"].array.compactMap { d in f.date(from: d["date"].str).map { Day(date: $0, totals: UsageTotals(json: d)) } }
        chats = json["chats"].array.map { Chat(id: $0["id"].str, title: $0["title"].str.nonEmpty ?? "Untitled chat", totals: UsageTotals(json: $0)) }
    }

    /// One bar per calendar day of the period, so a quiet day shows as a gap, not as a missing bar.
    func filled(now: Date = Date()) -> [Day] {
        var cal = Calendar(identifier: .gregorian); cal.timeZone = TimeZone(identifier: "UTC")!
        let today = cal.startOfDay(for: now)
        let byDay = Dictionary(uniqueKeysWithValues: days.map { (cal.startOfDay(for: $0.date), $0.totals) })
        return (0..<periodDays).reversed().compactMap { back in
            cal.date(byAdding: .day, value: -back, to: today).map { Day(date: $0, totals: byDay[$0] ?? UsageTotals()) }
        }
    }
}

extension AgentClient {
    func usage(days: Int) async throws -> UsageHistory {
        UsageHistory(json: try await send("/usage?days=\(days)"))
    }
}

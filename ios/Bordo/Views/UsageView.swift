import SwiftUI
import Charts

/// Token usage over time, from the agent's own record of every turn.
struct UsageHistoryView: View {
    let client: AgentClient
    @State private var days = 30
    @State private var usage = UsageHistory()
    @State private var loaded = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Picker("Period", selection: $days) {
                Text("7 days").tag(7); Text("30 days").tag(30); Text("90 days").tag(90)
            }.pickerStyle(.segmented)

            if let error { ErrorBanner(message: error) }

            if loaded, usage.total.turns == 0 {
                Text("No usage recorded in this period. Replies are counted from when this agent was updated.")
                    .font(.footnote).foregroundStyle(.secondary).padding(10)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
            } else if loaded {
                tiles
                chart
                if !usage.chats.isEmpty { topChats }
            }
        }
        .task(id: days) { await load() }
    }

    private var tiles: some View {
        let t = usage.total
        return LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 10) {
            tile("Read", TurnUsage.compact(t.totalInput), t.totalInput > 0 ? "\(Int((t.cachedShare * 100).rounded()))% from cache" : "")
            tile("Written", TurnUsage.compact(t.outputTokens), "\(t.modelCalls) model calls")
            tile("Replies", String(t.turns), t.turns > 0 ? "\(TurnUsage.compact(t.total / t.turns)) tokens each" : "")
            tile("Tool calls", String(t.toolCalls), t.turns > 0 ? "\(t.toolCalls / t.turns) per reply" : "")
        }
    }

    private func tile(_ title: String, _ value: String, _ sub: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(title).font(.caption).foregroundStyle(.secondary)
            Text(value).font(.title2.weight(.semibold))
            Text(sub.isEmpty ? " " : sub).font(.caption2).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(12).background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 12))
    }

    private var chart: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text("Tokens per day").font(.footnote.weight(.semibold))
            Chart(usage.filled()) { d in
                BarMark(x: .value("Day", d.date, unit: .day), y: .value("Tokens", d.totals.total))
                    .foregroundStyle(Theme.gradient)
            }
            .chartYAxis { AxisMarks { v in AxisGridLine(); AxisValueLabel { if let n = v.as(Int.self) { Text(TurnUsage.compact(n)) } } } }
            .frame(height: 180)
        }
        .padding(12).background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 12))
    }

    private var topChats: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Most expensive chats").font(.footnote.weight(.semibold))
            ForEach(usage.chats) { c in
                HStack(alignment: .firstTextBaseline) {
                    Text(c.title).font(.footnote).lineLimit(1)
                    Spacer(minLength: 8)
                    Text("\(TurnUsage.compact(c.totals.total)) · \(c.totals.turns) \(c.totals.turns == 1 ? "reply" : "replies")")
                        .font(.caption).foregroundStyle(.secondary)
                }
            }
        }
        .padding(12).frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 12))
    }

    private func load() async {
        do { usage = try await client.usage(days: days); error = nil } catch { self.error = error.localizedDescription }
        loaded = true
    }
}

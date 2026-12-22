import SwiftUI

/// Several quiet tool calls as one line: "Used 12 tools", or what is running now. Tap to see each.
struct ToolGroupCard: View {
    let messages: [ChatMessage]
    @State private var open = false

    private var tools: [ToolActivity] { messages.compactMap(\.tool) }
    private var running: [ToolActivity] { tools.filter { $0.status == .running } }
    private var failed: Int { tools.filter { $0.status == .error }.count }

    private var label: String {
        if let current = running.last { return "\(ToolCard.title(for: current)) · \(tools.count - running.count)/\(tools.count)" }
        return "Used \(tools.count) tools"
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Button { withAnimation(.snappy(duration: 0.2)) { open.toggle() } } label: {
                HStack(spacing: 8) {
                    if running.isEmpty {
                        Image(systemName: failed > 0 ? "exclamationmark.triangle.fill" : "checkmark.circle")
                            .foregroundStyle(failed > 0 ? Theme.danger : Theme.accent).frame(width: 18)
                    } else {
                        ProgressView().controlSize(.small)
                    }
                    Text(label).font(.footnote.weight(.medium)).foregroundStyle(.primary).lineLimit(1)
                    if failed > 0 { Text("\(failed) failed").font(.caption).foregroundStyle(Theme.danger) }
                    Spacer(minLength: 0)
                    Image(systemName: open ? "chevron.down" : "chevron.right").font(.caption.weight(.semibold)).foregroundStyle(.secondary)
                }
            }
            .buttonStyle(.plain)

            if open {
                ForEach(messages) { m in
                    if let t = m.tool { ToolCard(tool: t) }
                }
            }
        }
        .padding(.horizontal, 12).padding(.vertical, 9)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Theme.card, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 14, style: .continuous).stroke(Color(.separator).opacity(0.4), lineWidth: 0.5))
    }
}

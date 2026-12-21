import SwiftUI

/// The command list that drops above the composer when the user types "/".
struct SlashMenu: View {
    let commands: [SlashCommand]
    let pick: (SlashCommand) -> Void

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(commands) { c in
                    Button { pick(c) } label: {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            Text("/" + c.name).font(.system(.subheadline, design: .monospaced).weight(.semibold)).foregroundStyle(.primary)
                            if !c.hint.isEmpty { Text(c.hint).font(.caption).foregroundStyle(.secondary).lineLimit(1) }
                            Spacer(minLength: 8)
                        }
                        Text(c.description).font(.caption).foregroundStyle(.secondary).lineLimit(1).frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.top, 1)
                    }
                    .buttonStyle(.plain)
                    .padding(.horizontal, 14).padding(.vertical, 9)
                    .contentShape(Rectangle())
                    .accessibilityLabel("/\(c.name), \(c.description)")
                    if c.id != commands.last?.id { Divider().padding(.leading, 14) }
                }
            }
        }
        .frame(maxHeight: 44 * 5.5)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 16, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 16, style: .continuous).stroke(Color(.separator).opacity(0.5), lineWidth: 0.5))
        .padding(.horizontal, 12).padding(.top, 8)
        .transition(.move(edge: .bottom).combined(with: .opacity))
    }
}

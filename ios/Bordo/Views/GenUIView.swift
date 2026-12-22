import SwiftUI
import Charts

/// What a button in a card does: ask the chat to send the text. Set by the chat screen.
private struct GenUISendKey: EnvironmentKey { static let defaultValue: ((String) -> Void)? = nil }
extension EnvironmentValues {
    var genUISend: ((String) -> Void)? {
        get { self[GenUISendKey.self] }
        set { self[GenUISendKey.self] = newValue }
    }
}

/// The card for one ```bordo-ui block. If the block cannot be read (a newer agent, or it was cut
/// short), the raw text is shown as code instead of nothing.
struct GenUICard: View {
    let source: String

    var body: some View {
        if let spec = GenUISpec.parse(source) {
            GenUIContent(spec: spec)
        } else {
            CodeBlock(text: source, title: GenUISpec.fence)
        }
    }
}

private struct GenUIContent: View {
    let spec: GenUISpec

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if !spec.title.isEmpty { Text(spec.title).font(.headline) }
            ForEach(Array(spec.components.enumerated()), id: \.offset) { _, c in GenUIComponent(component: c) }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 14, style: .continuous).strokeBorder(Theme.hairline))
        .accessibilityElement(children: .contain)
    }
}

enum GenUIStyle {
    static func color(_ s: GenUISpec.State) -> Color {
        switch s {
        case .ok: return Theme.success
        case .warn: return Theme.warning
        case .error: return Theme.danger
        case .info: return Theme.info
        case .pending: return Theme.neutral
        }
    }
    static func icon(_ s: GenUISpec.State) -> String {
        switch s {
        case .ok: return "checkmark.circle.fill"
        case .warn: return "exclamationmark.triangle.fill"
        case .error: return "xmark.octagon.fill"
        case .info: return "info.circle.fill"
        case .pending: return "clock.fill"
        }
    }
    static func word(_ s: GenUISpec.State) -> String { s.rawValue }
}

private struct GenUIComponent: View {
    let component: GenUISpec.Component
    @Environment(\.genUISend) private var send
    @State private var confirming: String?

    var body: some View {
        switch component {
        case .text(let t, let style):
            Text(t)
                .font(style == "heading" ? .subheadline.bold() : style == "caption" ? .caption : .subheadline)
                .foregroundStyle(style == "caption" ? .secondary : .primary)
                .fixedSize(horizontal: false, vertical: true)
        case .status(let label, let state, let detail):
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Image(systemName: GenUIStyle.icon(state)).foregroundStyle(GenUIStyle.color(state))
                    .accessibilityLabel(GenUIStyle.word(state))
                VStack(alignment: .leading, spacing: 2) {
                    Text(label).font(.subheadline.weight(.semibold))
                    if !detail.isEmpty { Text(detail).font(.caption).foregroundStyle(.secondary) }
                }
            }
        case .keyValue(let items):
            VStack(alignment: .leading, spacing: 6) {
                ForEach(Array(items.enumerated()), id: \.offset) { _, it in
                    HStack(alignment: .firstTextBaseline) {
                        Text(it.label).font(.subheadline).foregroundStyle(.secondary)
                        Spacer(minLength: 12)
                        Text(it.value).font(.subheadline.monospacedDigit()).multilineTextAlignment(.trailing).textSelection(.enabled)
                    }
                }
            }
        case .table(let columns, let rows):
            // Drawn in place when it fits; scrolls sideways only when it is wider than the card.
            let grid = Grid(alignment: .leading, horizontalSpacing: 16, verticalSpacing: 6) {
                GridRow { ForEach(Array(columns.enumerated()), id: \.offset) { _, c in Text(c).font(.caption.bold()).foregroundStyle(.secondary) } }
                Divider()
                ForEach(Array(rows.enumerated()), id: \.offset) { _, r in
                    GridRow { ForEach(0..<columns.count, id: \.self) { i in Text(i < r.count ? r[i] : "").font(.subheadline).textSelection(.enabled) } }
                }
            }
            ViewThatFits(in: .horizontal) {
                grid.frame(maxWidth: .infinity, alignment: .leading)
                ScrollView(.horizontal, showsIndicators: false) { grid }
            }
        case .list(let items):
            VStack(alignment: .leading, spacing: 8) {
                ForEach(Array(items.enumerated()), id: \.offset) { _, it in
                    HStack(alignment: .top, spacing: 8) {
                        if let s = it.state {
                            Image(systemName: GenUIStyle.icon(s)).foregroundStyle(GenUIStyle.color(s)).font(.subheadline).accessibilityLabel(GenUIStyle.word(s))
                        }
                        VStack(alignment: .leading, spacing: 1) {
                            Text(it.title).font(.subheadline.weight(.medium))
                            if !it.subtitle.isEmpty { Text(it.subtitle).font(.caption).foregroundStyle(.secondary) }
                        }
                    }
                }
            }
        case .progress(let value, let label, let detail):
            VStack(alignment: .leading, spacing: 4) {
                HStack { Text(label).font(.subheadline); Spacer(); Text("\(Int((value * 100).rounded()))%").font(.caption.monospacedDigit()).foregroundStyle(.secondary) }
                GeometryReader { g in
                    ZStack(alignment: .leading) {
                        Capsule().fill(Color(.tertiarySystemFill))
                        Capsule().fill(Color.accentColor).frame(width: g.size.width * value)
                    }
                }
                .frame(height: 8)
                if !detail.isEmpty { Text(detail).font(.caption).foregroundStyle(.secondary) }
            }
            .accessibilityElement(children: .combine)
        case .chart(let kind, let labels, let values, let title, let unit):
            VStack(alignment: .leading, spacing: 6) {
                if !title.isEmpty { Text(title).font(.subheadline.weight(.semibold)) }
                let points = Array(zip(labels, values).enumerated())
                Chart {
                    ForEach(points, id: \.offset) { _, p in
                        if kind == "line" {
                            LineMark(x: .value("x", p.0), y: .value("y", p.1)).interpolationMethod(.monotone)
                            PointMark(x: .value("x", p.0), y: .value("y", p.1))
                        } else {
                            BarMark(x: .value("x", p.0), y: .value("y", p.1))
                        }
                    }
                }
                .chartYAxisLabel(unit)
                .chartXAxis { AxisMarks(values: .automatic(desiredCount: 5)) }
                .frame(height: 160)
                .accessibilityLabel(title.isEmpty ? "Chart" : title)
                .accessibilityValue(zip(labels, values).map { "\($0.0) \($0.1)\(unit)" }.joined(separator: ", "))
            }
        case .buttons(let buttons):
            VStack(alignment: .leading, spacing: 8) {
                ForEach(Array(buttons.enumerated()), id: \.offset) { _, b in
                    Button(b.label) { confirming = b.send }
                        .buttonStyle(.softCompact)
                        .disabled(send == nil)
                }
            }
            // The text comes from the agent, which may have read a web page. Showing it before it is
            // sent as the user's own message means a button cannot say one thing and do another.
            .confirmationDialog("Send this message?", isPresented: Binding(get: { confirming != nil }, set: { if !$0 { confirming = nil } }), titleVisibility: .visible) {
                Button("Send") { if let t = confirming { send?(t) }; confirming = nil }
                Button("Cancel", role: .cancel) { confirming = nil }
            } message: { Text(confirming ?? "") }
        case .link(let label, let url):
            Link(destination: url) {
                VStack(alignment: .leading, spacing: 1) {
                    Label(label, systemImage: "arrow.up.right.square").font(.subheadline)
                    Text(url.host ?? "").font(.caption).foregroundStyle(.secondary)
                }
            }
        case .unsupported(let type):
            Text("(\(type) is not supported by this version of the app)").font(.caption).foregroundStyle(.secondary)
        }
    }
}

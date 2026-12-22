import SwiftUI
import UIKit

struct StatusBadge: View {
    let status: String

    static func tone(_ status: String) -> Tone {
        switch status.lowercased() {
        case "running", "healthy", "success", "succeeded", "ready", "approved", "auto_approved": return .success
        case "deploying", "building", "pending", "queued", "in_progress", "progressing": return .warning
        case "failed", "error", "unhealthy", "rolled_back", "unreachable", "not ready": return .danger
        default: return .neutral
        }
    }
    static func color(_ status: String) -> Color { tone(status).color }

    var body: some View {
        let tone = Self.tone(status)
        let label = status.isEmpty ? "unknown" : status.replacingOccurrences(of: "_", with: " ")
        // A glyph as well as a colour, so the state reads without telling red from green.
        Label(label, systemImage: tone.icon)
            .labelStyle(BadgeLabelStyle())
            .font(.caption.weight(.semibold))
            .foregroundStyle(tone.color)
            .padding(.horizontal, 9).padding(.vertical, 4)
            .background(tone.tint, in: Capsule())
            .fixedSize()
            .accessibilityElement(children: .ignore)
            .accessibilityLabel("Status: \(label)")
    }
}

private struct BadgeLabelStyle: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(spacing: 4) {
            configuration.icon.font(.caption2)
            configuration.title
        }
    }
}

/// A one-line note with a tone: warnings, confirmations and errors that sit inside a screen.
/// The text stays in the primary colour so it reads at full contrast; the tone lives in the glyph,
/// the tint and the edge.
struct Notice: View {
    let tone: Tone
    let message: String
    var icon: String?
    var retry: (() -> Void)?

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: icon ?? tone.icon).foregroundStyle(tone.color).font(.body).padding(.top, 1)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 8) {
                Text(message).font(.subheadline).foregroundStyle(.primary).fixedSize(horizontal: false, vertical: true)
                if let retry { Button("Try again", action: retry).buttonStyle(.softCompact) }
            }
            Spacer(minLength: 0)
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(tone.tint, in: RoundedRectangle(cornerRadius: Theme.radiusSmall, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: Theme.radiusSmall, style: .continuous).strokeBorder(tone.color.opacity(0.35), lineWidth: 0.5))
        .accessibilityElement(children: .combine)
    }
}

struct CopyButton: View {
    let text: String
    @State private var copied = false

    var body: some View {
        Button {
            UIPasteboard.general.string = text
            copied = true
            Task { try? await Task.sleep(for: .seconds(1.5)); copied = false }
        } label: {
            Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc")
        }
        .buttonStyle(.softCompact)
        .sensoryFeedback(.success, trigger: copied) { _, new in new }
    }
}

struct CodeBlock: View {
    let text: String
    var title: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Text(title ?? "").font(.footnote).foregroundStyle(.secondary)
                Spacer()
                CopyButton(text: text)
            }
            ScrollView(.horizontal, showsIndicators: false) {
                Text(text)
                    .font(.system(.footnote, design: .monospaced))
                    .textSelection(.enabled)
                    .fixedSize(horizontal: true, vertical: true)
            }
        }
        .padding(12)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: Theme.radiusSmall, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: Theme.radiusSmall, style: .continuous).strokeBorder(Theme.hairline, lineWidth: 0.5))
    }
}

struct ErrorBanner: View {
    let message: String
    var retry: (() -> Void)?
    var body: some View { Notice(tone: .danger, message: message, retry: retry) }
}

/// Nothing here yet. Says what the thing is and offers the next step, instead of only a hint.
struct EmptyStateView: View {
    let icon: String
    let title: String
    var hint: String = ""
    var actionTitle: String?
    var action: (() -> Void)?

    var body: some View {
        ContentUnavailableView {
            Label(title, systemImage: icon)
        } description: {
            if !hint.isEmpty { Text(hint) }
        } actions: {
            if let actionTitle, let action {
                Button(actionTitle, action: action).buttonStyle(PrimaryButtonStyle(fullWidth: false)).padding(.top, 4)
            }
        }
    }
}

/// Shown while a screen's first load is in flight, so an empty list is never mistaken for "nothing here".
struct LoadingView: View {
    var label = "Loading…"
    var body: some View {
        VStack(spacing: 12) {
            ProgressView()
            Text(label).font(.subheadline).foregroundStyle(.secondary)
        }
        .accessibilityElement(children: .combine)
    }
}

/// A short heading above a group of rows.
struct SectionLabel: View {
    let text: String
    init(_ text: String) { self.text = text }
    var body: some View {
        Text(text).font(.footnote.weight(.semibold)).foregroundStyle(.secondary).textCase(nil)
            .accessibilityAddTraits(.isHeader)
    }
}

/// Loads async data, refreshes on pull and on a timer, and keeps the last good value on failure.
@MainActor
final class Loader<T>: ObservableObject {
    @Published private(set) var value: T?
    @Published private(set) var error: String?
    @Published private(set) var loading = false
    /// True once the first attempt has finished, successfully or not.
    @Published private(set) var hasLoaded = false
    private let fetch: () async throws -> T

    init(_ fetch: @escaping () async throws -> T) { self.fetch = fetch }

    func reload() async {
        loading = true
        defer { loading = false; hasLoaded = true }
        do { value = try await fetch(); error = nil }
        catch is CancellationError { }
        catch let e as URLError where e.code == .cancelled { }
        catch { self.error = error.localizedDescription }
    }

    /// Reloads now and every `interval` seconds until the view disappears.
    func poll(every interval: Double = 10) async {
        while !Task.isCancelled {
            await reload()
            try? await Task.sleep(for: .seconds(interval))
        }
    }
}

/// Round app/region glyph: first letter on the accent gradient.
struct Avatar: View {
    let name: String
    var size: CGFloat = 40
    var body: some View {
        Text(name.first.map { String($0).uppercased() } ?? "?")
            .font(.system(size: size * 0.42, weight: .bold, design: .rounded))
            .foregroundStyle(.white)
            .frame(width: size, height: size)
            .background(Theme.gradient, in: RoundedRectangle(cornerRadius: size * 0.3, style: .continuous))
            .accessibilityHidden(true)
    }
}

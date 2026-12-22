import SwiftUI
import UIKit

// MARK: - Color tokens
//
// Every foreground colour here is chosen to clear WCAG AA (4.5:1) against the surfaces it is used
// on, in both appearances. The system `.green`/`.orange`/`.red` are tuned for fills, not text:
// on white they measure 2.2:1/2.2:1/3.6:1. The brand red is the opposite problem: dark enough for
// light mode (8.8:1 on white) but only 1.9:1 on a dark card, so it gets a lighter dark-mode twin.

extension Color {
    /// A colour that switches between two hex values with the interface style.
    static func adaptive(light: UInt32, dark: UInt32) -> Color {
        Color(uiColor: UIColor { $0.userInterfaceStyle == .dark ? UIColor(hex: dark) : UIColor(hex: light) })
    }
    init(hex: UInt32) { self.init(uiColor: UIColor(hex: hex)) }
}

extension UIColor {
    convenience init(hex: UInt32) {
        self.init(red: CGFloat((hex >> 16) & 0xFF) / 255, green: CGFloat((hex >> 8) & 0xFF) / 255,
                  blue: CGFloat(hex & 0xFF) / 255, alpha: 1)
    }
}

/// What a status means, independent of how it is drawn. Colour is never the only signal:
/// every tone also carries a glyph.
enum Tone: Equatable {
    case success, warning, danger, info, neutral

    var color: Color {
        switch self {
        case .success: return Theme.success
        case .warning: return Theme.warning
        case .danger: return Theme.danger
        case .info: return Theme.info
        case .neutral: return Theme.neutral
        }
    }
    var icon: String {
        switch self {
        case .success: return "checkmark.circle.fill"
        case .warning: return "exclamationmark.triangle.fill"
        case .danger: return "xmark.octagon.fill"
        case .info: return "info.circle.fill"
        case .neutral: return "circle.dashed"
        }
    }
    /// Soft background that keeps the tone's text at 4.5:1 or better.
    var tint: Color { color.opacity(0.14) }
}

enum Theme {
    // Brand
    /// Bordeaux red as text, icons and tint. Lightens in dark mode so it stays readable.
    static let accent = Color.adaptive(light: 0x8C1F3D, dark: 0xFF7A96)
    /// Fills that carry white text: 7:1 or better at both ends, in both appearances.
    static let fillTop = Color(hex: 0xA3284B)
    static let fillBottom = Color(hex: 0x7D1A35)
    static let gradient = LinearGradient(colors: [fillTop, fillBottom], startPoint: .topLeading, endPoint: .bottomTrailing)
    /// Kept for call sites that want a lighter brand tone for decoration only (never for text).
    static let accentLight = fillTop

    // Status text/icon colours
    static let success = Color.adaptive(light: 0x16692B, dark: 0x4CD964)
    static let warning = Color.adaptive(light: 0x8F4200, dark: 0xFFB340)
    static let danger = Color.adaptive(light: 0xC4251B, dark: 0xFF6961)
    static let info = Color.adaptive(light: 0x0A58C2, dark: 0x6CB2FF)
    static let neutral = Color.adaptive(light: 0x5F5F66, dark: 0xA1A1A8)
    /// Solid destructive fill that carries white text.
    static let dangerFill = Color(hex: 0xC4251B)

    // Surfaces
    static let background = Color(.systemGroupedBackground)
    static let card = Color(.secondarySystemGroupedBackground)
    static let hairline = Color(.separator).opacity(0.55)

    // Shape and rhythm
    static let radius: CGFloat = 16
    static let radiusSmall: CGFloat = 12
    static let minTap: CGFloat = 44
}

extension View {
    /// Rounded surface used for panels. A hairline keeps its edge visible against the background
    /// in both appearances, which a fill difference alone does not.
    func card(padding: CGFloat = 14) -> some View {
        self.padding(padding)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Theme.card, in: RoundedRectangle(cornerRadius: Theme.radius, style: .continuous))
            .overlay(RoundedRectangle(cornerRadius: Theme.radius, style: .continuous).strokeBorder(Theme.hairline, lineWidth: 0.5))
    }

    /// A List row that looks like a floating card.
    func cardRow() -> some View {
        self.card(padding: 14)
            .listRowInsets(EdgeInsets(top: 5, leading: 16, bottom: 5, trailing: 16))
            .listRowSeparator(.hidden)
            .listRowBackground(Color.clear)
    }

    /// A List row with no card, for banners and notes that sit between cards.
    func plainRow(top: CGFloat = 5, bottom: CGFloat = 5) -> some View {
        self.listRowInsets(EdgeInsets(top: top, leading: 16, bottom: bottom, trailing: 16))
            .listRowSeparator(.hidden)
            .listRowBackground(Color.clear)
    }

    func screenBackground() -> some View {
        self.scrollContentBackground(.hidden).background(Theme.background)
    }
}

// MARK: - Buttons

/// The one primary action on a screen: brand fill, white label, 50pt tall.
struct PrimaryButtonStyle: ButtonStyle {
    var destructive = false
    var fullWidth = true
    @Environment(\.isEnabled) private var enabled

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.body.weight(.semibold))
            .foregroundStyle(enabled ? Color.white : Color.secondary)
            .frame(maxWidth: fullWidth ? .infinity : nil, minHeight: 50)
            .padding(.horizontal, fullWidth ? 0 : 20)
            .background {
                RoundedRectangle(cornerRadius: 14, style: .continuous)
                    .fill(enabled ? AnyShapeStyle(destructive ? AnyShapeStyle(Theme.dangerFill) : AnyShapeStyle(Theme.gradient))
                                  : AnyShapeStyle(Color(.tertiarySystemFill)))
            }
            .opacity(configuration.isPressed ? 0.85 : 1)
            .scaleEffect(configuration.isPressed ? 0.98 : 1)
            .animation(.snappy(duration: 0.15), value: configuration.isPressed)
            .contentShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
    }
}

/// A quieter action next to a primary one: tinted fill, brand text.
struct SoftButtonStyle: ButtonStyle {
    var tone: Tone? = nil
    var compact = false
    @Environment(\.isEnabled) private var enabled

    func makeBody(configuration: Configuration) -> some View {
        let c = tone?.color ?? Theme.accent
        configuration.label
            .font((compact ? Font.footnote : Font.body).weight(.semibold))
            .foregroundStyle(enabled ? c : Color.secondary)
            .padding(.horizontal, compact ? 12 : 16)
            .frame(minHeight: compact ? 34 : 44)
            .background((enabled ? c.opacity(0.12) : Color(.tertiarySystemFill)), in: Capsule())
            .opacity(configuration.isPressed ? 0.7 : 1)
            .contentShape(Capsule())
    }
}

extension ButtonStyle where Self == PrimaryButtonStyle {
    static var primary: PrimaryButtonStyle { PrimaryButtonStyle() }
    static var destructivePrimary: PrimaryButtonStyle { PrimaryButtonStyle(destructive: true) }
}
extension ButtonStyle where Self == SoftButtonStyle {
    static var soft: SoftButtonStyle { SoftButtonStyle() }
    static var softCompact: SoftButtonStyle { SoftButtonStyle(compact: true) }
}

// MARK: - Haptics

enum Haptics {
    static func tap(_ style: UIImpactFeedbackGenerator.FeedbackStyle = .light) { UIImpactFeedbackGenerator(style: style).impactOccurred() }
    static func success() { UINotificationFeedbackGenerator().notificationOccurred(.success) }
}

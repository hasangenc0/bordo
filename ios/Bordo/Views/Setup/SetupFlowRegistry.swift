import SwiftUI

/// Where the real setup/removal models get plugged in. The screens are generic over the model
/// protocols, so the app wires concrete models here (once, at launch) and the entry points
/// (Servers list, server settings) stay free of any model knowledge.
@MainActor
enum SetupFlowRegistry {
    /// Builds the setup flow. `close` dismisses it (after Done, or after Cancel has cleaned up).
    static var makeSetup: ((_ close: @escaping () -> Void) -> AnyView)?
    /// Builds the removal flow for a server.
    /// `close(true)` means the server was removed, so the caller should forget the profile.
    static var makeRemoval: ((_ profile: ServerProfile, _ close: @escaping (_ removed: Bool) -> Void) -> AnyView)?
}

/// Shown by the entry points until a real model is wired in.
struct SetupUnavailableView: View {
    let close: () -> Void
    var body: some View {
        NavigationStack {
            EmptyStateView(icon: "wrench.and.screwdriver", title: "Not available yet", hint: "Guided setup isn't ready in this build.")
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Close", action: close) } }
        }
    }
}

/// Sheet content for "Set up a new server".
struct SetupFlowHost: View {
    let close: () -> Void
    var body: some View {
        if let make = SetupFlowRegistry.makeSetup { make(close) } else { SetupUnavailableView(close: close) }
    }
}

/// Sheet content for "Remove this server".
struct RemovalFlowHost: View {
    let profile: ServerProfile
    let close: (_ removed: Bool) -> Void
    var body: some View {
        if let make = SetupFlowRegistry.makeRemoval { make(profile, close) } else { SetupUnavailableView { close(false) } }
    }
}

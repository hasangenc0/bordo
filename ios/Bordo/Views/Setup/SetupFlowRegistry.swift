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

/// Sheet content for "Set up a new server". Uses the real coordinator unless a test or preview
/// registered another model.
struct SetupFlowHost: View {
    let close: () -> Void
    @EnvironmentObject private var profiles: ProfileStore
    var body: some View {
        if let make = SetupFlowRegistry.makeSetup { make(close) } else { LiveSetupFlow(profiles: profiles, close: close) }
    }
}

private struct LiveSetupFlow: View {
    @StateObject private var model: ServerSetupCoordinator
    let close: () -> Void
    init(profiles: ProfileStore, close: @escaping () -> Void) {
        _model = StateObject(wrappedValue: ServerSetupCoordinator(
            environment: .live(profiles: profiles, deviceName: UIDevice.current.name, cliVersion: "")))
        self.close = close
    }
    var body: some View { ServerSetupView(model: model, close: close) }
}

/// Sheet content for "Remove this server".
struct RemovalFlowHost: View {
    let profile: ServerProfile
    let close: (_ removed: Bool) -> Void
    var body: some View {
        if let make = SetupFlowRegistry.makeRemoval { make(profile, close) } else { LiveRemovalFlow(profile: profile, close: close) }
    }
}

/// Asks for what removal may need midway: a Hetzner token that is no longer stored, or a fresh
/// Cloudflare sign-in. Both are optional answers, so a user can always back out.
@MainActor
private final class RemovalPrompter: ObservableObject {
    @Published var askingForToken = false
    @Published var token = ""
    private var continuation: CheckedContinuation<String?, Never>?

    func requestToken() async -> String? {
        token = ""
        askingForToken = true
        return await withCheckedContinuation { continuation = $0 }
    }

    func answer(_ value: String?) {
        askingForToken = false
        continuation?.resume(returning: value)
        continuation = nil
    }
}

private struct LiveRemovalFlow: View {
    @StateObject private var model: ServerRemovalCoordinator
    @StateObject private var prompter = RemovalPrompter()
    let profile: ServerProfile
    let close: (_ removed: Bool) -> Void

    init(profile: ServerProfile, close: @escaping (_ removed: Bool) -> Void) {
        let env = SetupEnvironment.live(profiles: NoProfileSink(), deviceName: UIDevice.current.name)
        _model = StateObject(wrappedValue: ServerRemovalCoordinator(profileID: profile.id, environment: env))
        self.profile = profile
        self.close = close
    }

    var body: some View {
        ServerRemovalView(model: model, serverName: profile.displayName, close: close)
            .onAppear {
                model.requestHetznerToken = { [prompter] in await prompter.requestToken() }
                model.requestCloudflareSignIn = {
                    let env = SetupEnvironment.live(profiles: NoProfileSink(), deviceName: UIDevice.current.name)
                    let session = CloudflareSession(oauth: env.oauth, store: env.cloudflareTokens, now: env.now)
                    return (try? await session.signIn(presenter: env.presenter)) != nil
                }
            }
            .sheet(isPresented: $prompter.askingForToken, onDismiss: { prompter.answer(nil) }) {
                NavigationStack {
                    Form {
                        Section {
                            SecureField("Hetzner API token", text: $prompter.token)
                                .textInputAutocapitalization(.never).autocorrectionDisabled()
                        } footer: {
                            Text("Bordo needs it once more to delete the server. It is not kept after removal.")
                        }
                        Button("Continue") { prompter.answer(SetupLogic.sanitizeToken(prompter.token)) }
                            .disabled(!SetupLogic.canSubmitSecret(prompter.token))
                    }
                    .navigationTitle("Hetzner token")
                    .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Cancel") { prompter.answer(nil) } } }
                }
                .presentationDetents([.medium])
            }
    }
}

/// Removal never saves profiles; the caller forgets the profile when the flow reports success.
@MainActor private final class NoProfileSink: SetupProfileSink {
    func saveProfile(_ profile: ServerProfile, secrets: ServerSecrets) {}
    func deleteProfile(id: UUID) {}
}

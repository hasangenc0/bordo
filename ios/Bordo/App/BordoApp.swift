import SwiftUI

@main
struct BordoApp: App {
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @StateObject private var profiles = ProfileStore()
    @StateObject private var connection = ConnectionManager()
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(profiles)
                .environmentObject(connection)
                .tint(Theme.accent)
                .onChange(of: scenePhase) { _, phase in
                    if phase == .active { Task { await connection.resumeIfNeeded() } }
                }
                .onChange(of: connection.client.map(ObjectIdentifier.init)) { _, id in
                    if id != nil, let client = connection.client { Task { await PushRegistrar.shared.activate(client: client) } }
                }
        }
    }
}

struct RootView: View {
    @EnvironmentObject var connection: ConnectionManager

    var body: some View {
        Group {
            if connection.state == .connected, let client = connection.client {
                MainTabView(client: client)
                    .id(ObjectIdentifier(client)) // a different server means fresh view models
                    .overlay(alignment: .top) {
                        if connection.reconnecting {
                            Label("Reconnecting…", systemImage: "arrow.triangle.2.circlepath")
                                .font(.footnote.weight(.medium))
                                .padding(.horizontal, 12).padding(.vertical, 6)
                                .background(.ultraThinMaterial, in: Capsule())
                                .padding(.top, 4)
                                .transition(.opacity)
                                .allowsHitTesting(false)
                        }
                    }
                    .animation(.default, value: connection.reconnecting)
            } else {
                ServersView()
            }
        }
        .alert(item: $connection.trustRequest) { req in
            Alert(
                title: Text("Trust this server?"),
                message: Text("First connection to \(req.profile.host).\n\nHost key fingerprint:\n\(req.fingerprint)\n\nCompare it with `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the server."),
                primaryButton: .default(Text("Trust and connect")) { Task { await connection.trust(req) } },
                secondaryButton: .cancel()
            )
        }
    }
}

enum Theme {
    /// Bordeaux red, after the name.
    static let accent = Color(red: 0.55, green: 0.12, blue: 0.24)
    static let accentLight = Color(red: 0.80, green: 0.27, blue: 0.40)
    static let gradient = LinearGradient(colors: [accentLight, accent], startPoint: .topLeading, endPoint: .bottomTrailing)
    static let radius: CGFloat = 16
    static let background = Color(.systemGroupedBackground)
    static let card = Color(.secondarySystemGroupedBackground)
}

extension View {
    /// Rounded surface used for list rows and panels.
    func card(padding: CGFloat = 14) -> some View {
        self.padding(padding)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Theme.card, in: RoundedRectangle(cornerRadius: Theme.radius, style: .continuous))
    }

    /// A List row that looks like a floating card.
    func cardRow() -> some View {
        self.padding(14)
            .background(Theme.card, in: RoundedRectangle(cornerRadius: Theme.radius, style: .continuous))
            .listRowInsets(EdgeInsets(top: 5, leading: 16, bottom: 5, trailing: 16))
            .listRowSeparator(.hidden)
            .listRowBackground(Color.clear)
    }

    func screenBackground() -> some View {
        self.scrollContentBackground(.hidden).background(Theme.background)
    }
}

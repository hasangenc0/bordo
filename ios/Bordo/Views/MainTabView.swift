import SwiftUI

/// Lets any screen hand the agent a task ("change the code", ...) and jump to the chat.
@MainActor
final class Router: ObservableObject {
    enum Tab: Hashable { case chat, apps, regions, observe, settings }
    @Published var tab: Tab = .chat
    @Published var pendingPrompt: String?

    func ask(_ text: String) { pendingPrompt = text; tab = .chat }
}

struct MainTabView: View {
    let client: AgentClient
    @StateObject private var router = Router()

    var body: some View {
        TabView(selection: $router.tab) {
            ChatTab(client: client)
                .tabItem { Label("Chat", systemImage: "sparkles") }.tag(Router.Tab.chat)
            AppsView(client: client)
                .tabItem { Label("Apps", systemImage: "shippingbox") }.tag(Router.Tab.apps)
            RegionsView(client: client)
                .tabItem { Label("Regions", systemImage: "globe") }.tag(Router.Tab.regions)
            ObserveView(client: client)
                .tabItem { Label("Observe", systemImage: "chart.xyaxis.line") }.tag(Router.Tab.observe)
            SettingsView(client: client)
                .tabItem { Label("Settings", systemImage: "gearshape") }.tag(Router.Tab.settings)
        }
        .environmentObject(router)
    }
}

struct SettingsView: View {
    let client: AgentClient
    @EnvironmentObject var connection: ConnectionManager
    @EnvironmentObject var profiles: ProfileStore
    @State private var removing: ServerProfile?
    @State private var confirmingDisconnect = false

    var body: some View {
        NavigationStack {
            List {
                Section {
                    NavigationLink {
                        ConnectView(api: client, afterAgentRestart: { await connection.resumeIfNeeded() })
                    } label: {
                        Label("Connect services", systemImage: "link.badge.plus")
                    }
                } footer: {
                    Text("GitHub, MCP servers such as Google Workspace, secrets and restarts, without opening a terminal.")
                }
                NotificationsSection(client: client)
                if let p = connection.profile {
                    Section("Connected") {
                        LabeledContent("Server", value: p.displayName)
                        if p.transport == .https {
                            LabeledContent("Agent", value: "\(p.baseURL?.host ?? p.url) via Cloudflare")
                        } else {
                            LabeledContent("SSH", value: "\(p.username)@\(p.host):\(p.sshPort)")
                            LabeledContent("Agent", value: "127.0.0.1:\(p.agentPort) via tunnel")
                            if let fp = HostKeyStore.trusted(p.hostKeyID) {
                                LabeledContent("Host key") { Text(HostKeyStore.fingerprint(openSSH: fp)).font(.caption.monospaced()).textSelection(.enabled) }
                            }
                        }
                    }
                }
                Section {
                    Button("Disconnect", role: .destructive) { confirmingDisconnect = true }
                        .confirmationDialog("Disconnect from this server?", isPresented: $confirmingDisconnect, titleVisibility: .visible) {
                            Button("Disconnect", role: .destructive) {
                                // Forget the last server, or the Servers screen would reopen it straight away.
                                UserDefaults.standard.removeObject(forKey: "bordo.lastProfile")
                                Task { await connection.disconnect() }
                            }
                        } message: { Text("You can reconnect from the server list. Running agent work carries on.") }
                }
                // Only for servers the guided setup created, since it knows what to clean up.
                if let p = connection.profile, p.createdBySetup {
                    Section {
                        Button("Remove this server", role: .destructive) { removing = p }
                    } footer: {
                        Text("Deletes the server, its data and its web address.")
                    }
                }
            }
            .navigationTitle("Settings")
            .fullScreenCover(item: $removing) { p in
                RemovalFlowHost(profile: p) { removed in
                    removing = nil
                    if removed { UserDefaults.standard.removeObject(forKey: "bordo.lastProfile"); Task { await connection.disconnect(); profiles.delete(p) } }
                }
            }
        }
    }
}

/// Which notifications to get, and a way to check they work.
struct NotificationsSection: View {
    let client: AgentClient
    @State private var finished = PushKind.finished.enabled
    @State private var approval = PushKind.approval.enabled
    @State private var failed = PushKind.failed.enabled
    @State private var testing = false
    @State private var result: String?

    var body: some View {
        Section {
            Toggle("Run finished", isOn: bind($finished, .finished))
            Toggle("Approval needed", isOn: bind($approval, .approval))
            Toggle("Run failed", isOn: bind($failed, .failed))
            Button {
                testing = true
                result = nil
                Task {
                    result = (try? await client.testPush()) ?? "Couldn't reach the agent."
                    testing = false
                }
            } label: {
                HStack { Text("Send a test notification"); if testing { Spacer(); ProgressView() } }
            }
            .disabled(testing)
            if let result { Text(result).font(.footnote).foregroundStyle(.secondary).accessibilityLabel("Result: \(result)") }
        } header: {
            Text("Notifications")
        } footer: {
            Text("Sent only when the app is closed and a run takes longer than 20 seconds, or the agent is waiting for you.")
        }
    }

    private func bind(_ state: Binding<Bool>, _ kind: PushKind) -> Binding<Bool> {
        Binding(get: { state.wrappedValue }, set: {
            state.wrappedValue = $0
            kind.enabled = $0
            PushRegistrar.shared.preferencesChanged()
        })
    }
}

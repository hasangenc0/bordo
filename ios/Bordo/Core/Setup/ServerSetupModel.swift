import Foundation

// The contract between the setup screens and the logic behind them. The views only know these types.

struct SetupZone: Identifiable, Hashable { let id: String; let name: String; let accountID: String }

enum LLMProvider: String, CaseIterable, Identifiable { case deepseek, anthropic; var id: String { rawValue } }

struct SetupProgress: Equatable { var label: String; var fraction: Double }

struct SetupFailure: Equatable { var title: String; var message: String; var canRetry: Bool }

enum SetupStep: Equatable {
    case welcome
    case cloudflareSignIn
    case chooseDomain(zones: [SetupZone])
    case hetznerToken
    case llmKey
    case provisioning(SetupProgress)
    case done(serverName: String)
    case failed(SetupFailure)
}

@MainActor protocol ServerSetupModel: ObservableObject {
    var step: SetupStep { get }
    var hostnamePreview: String? { get }            // e.g. "agent.example.com" once chosen
    var notice: String? { get }                     // a non-fatal heads-up for the current screen
    var inputError: String? { get }                 // why the last typed input was refused
    /// Whether the server gets the Hetzner token so the agent can add machines (default true). Chosen on the Hetzner step.
    var allowMachines: Bool { get }
    func setAllowMachines(_ on: Bool)
    func start()                                     // welcome -> cloudflareSignIn
    func signInWithCloudflare() async               // runs ASWebAuthenticationSession (injectable presenter), then lists zones
    func chooseDomain(_ zone: SetupZone, subdomain: String)
    func submitHetznerToken(_ token: String) async  // validates it, then -> llmKey
    func submitLLM(provider: LLMProvider, key: String) async   // starts provisioning
    func retry() async
    func cancel() async                              // removes anything created so far (tunnel+DNS, firewall, server)
}

enum RemovalStep: Equatable { case confirm, removing(SetupProgress), done, failed(SetupFailure) }

@MainActor protocol ServerRemovalModel: ObservableObject {
    var step: RemovalStep { get }
    func remove() async                              // deletes server, firewall, tunnel, DNS record, paired profile; needs Hetzner token + Cloudflare token (prompting via the same models if absent)
}

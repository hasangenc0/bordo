import Foundation

// The contract between the setup screens and the logic behind them. The views only know these types.

struct SetupZone: Identifiable, Hashable { let id: String; let name: String; let accountID: String }


struct SetupProgress: Equatable { var label: String; var fraction: Double }

struct SetupFailure: Equatable { var title: String; var message: String; var canRetry: Bool }

enum SetupStep: Equatable {
    case welcome
    case cloudflareSignIn
    case chooseDomain(zones: [SetupZone])
    case hetznerToken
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
    func submitHetznerToken(_ token: String) async  // validates it, then starts creating the server
    /// Signs the new server in to a model provider (OpenRouter). Nil until the server is paired.
    func modelLogin() -> ModelLoginModel?
    func retry() async
    func cancel() async                              // removes anything created so far (tunnel+DNS, firewall, server)
}

enum RemovalStep: Equatable { case confirm, removing(SetupProgress), done, failed(SetupFailure) }

@MainActor protocol ServerRemovalModel: ObservableObject {
    var step: RemovalStep { get }
    /// For a server that is broken or already gone from the cloud: forget it on this phone without deleting anything in Hetzner or Cloudflare.
    func forgetOnThisPhone()
    func remove() async                              // deletes server, firewall, tunnel, DNS record, paired profile; needs Hetzner token + Cloudflare token (prompting via the same models if absent)
}

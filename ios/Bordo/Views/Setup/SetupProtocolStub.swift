// TEMPORARY: copy of the setup model protocol owned by the logic worker (Core/Setup/ServerSetupModel.swift).
// Delete this whole file at integration, when the real ServerSetupModel.swift lands.
import Foundation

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
    var hostnamePreview: String? { get }
    func start()
    func signInWithCloudflare() async
    func chooseDomain(_ zone: SetupZone, subdomain: String)
    func submitHetznerToken(_ token: String) async
    func submitLLM(provider: LLMProvider, key: String) async
    func retry() async
    func cancel() async
}
enum RemovalStep: Equatable { case confirm, removing(SetupProgress), done, failed(SetupFailure) }
@MainActor protocol ServerRemovalModel: ObservableObject {
    var step: RemovalStep { get }
    func remove() async
}

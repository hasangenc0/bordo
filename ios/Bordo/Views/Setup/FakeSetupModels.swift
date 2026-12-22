import Foundation

/// Scriptable stand-ins for the real setup models. Used by SwiftUI previews and the unit tests.
/// Every action records itself in `calls`, and moves to the step given in `script`.
@MainActor
final class FakeServerSetupModel: ServerSetupModel {
    @Published var step: SetupStep
    @Published var hostnamePreview: String?
    @Published var notice: String?
    @Published var inputError: String?
    @Published var allowMachines = true
    private(set) var calls: [String] = []
    private(set) var cancelled = false

    var zones: [SetupZone]
    /// Set one of these to make the matching action end in a failure instead of moving on.
    var failOnSignIn: SetupFailure?
    var failOnToken: SetupFailure?
    var failOnLLM: SetupFailure?
    /// What `retry()` does: move to this step (default: back to the token screen).
    var stepAfterRetry: SetupStep = .hetznerToken
    var serverName = "agent.example.com"

    init(step: SetupStep = .welcome,
         zones: [SetupZone] = [SetupZone(id: "z1", name: "example.com", accountID: "a1"),
                               SetupZone(id: "z2", name: "mysite.dev", accountID: "a1")]) {
        self.step = step
        self.zones = zones
    }

    func start() { calls.append("start"); if step == .welcome { step = .cloudflareSignIn } }

    func signInWithCloudflare() async {
        calls.append("signIn")
        step = failOnSignIn.map(SetupStep.failed) ?? .chooseDomain(zones: zones)
    }

    func chooseDomain(_ zone: SetupZone, subdomain: String) {
        calls.append("domain:\(zone.name):\(subdomain)")
        hostnamePreview = SetupLogic.hostname(subdomain: subdomain, zone: zone.name)
        step = .hetznerToken
    }

    func setAllowMachines(_ on: Bool) { calls.append("machines:\(on)"); allowMachines = on }

    func submitHetznerToken(_ token: String) async {
        calls.append("token:\(token.count)")
        step = failOnToken.map(SetupStep.failed) ?? .llmKey
    }

    func submitLLM(provider: LLMProvider, key: String) async {
        calls.append("llm:\(provider.rawValue):\(key.count)")
        if let f = failOnLLM { step = .failed(f); return }
        step = .provisioning(SetupProgress(label: "Creating your server", fraction: 0.2))
    }

    /// Test/preview helper to move provisioning along.
    func advanceProvisioning(label: String, fraction: Double) {
        step = fraction >= 1 ? .done(serverName: serverName) : .provisioning(SetupProgress(label: label, fraction: fraction))
    }

    func retry() async { calls.append("retry"); step = stepAfterRetry }
    func cancel() async { calls.append("cancel"); cancelled = true }
}

@MainActor
final class FakeServerRemovalModel: ServerRemovalModel {
    @Published var step: RemovalStep
    private(set) var calls: [String] = []
    var failure: SetupFailure?

    init(step: RemovalStep = .confirm) { self.step = step }

    func remove() async {
        calls.append("remove")
        step = .removing(SetupProgress(label: "Removing your server", fraction: 0.5))
        step = failure.map(RemovalStep.failed) ?? .done
    }
}

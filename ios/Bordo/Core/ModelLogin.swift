import Foundation

/// Which model the server talks to, and signing in to OpenRouter instead of pasting an API key.
/// `AgentClient` implements it; the sign-in itself runs on the server, so the key never reaches the phone.
protocol ModelLoginAPI: Sendable {
    func llmStatus() async throws -> LLMStatus
    /// The OpenRouter sign-in link to open in the browser.
    func openRouterStart() async throws -> URL
    func openRouterDisconnect() async throws -> LLMStatus
}

struct LLMStatus: Equatable, Sendable {
    /// "openrouter", "anthropic", "api-key" or "none".
    var provider: String
    var model: String
    /// False when the server has no public address for OpenRouter to send the browser back to.
    var canSignIn: Bool
}

extension AgentClient: ModelLoginAPI {
    private func parseLLM(_ j: JSON) -> LLMStatus {
        LLMStatus(provider: j["provider"].string ?? "none", model: j["model"].string ?? "", canSignIn: j["can_sign_in"].bool ?? false)
    }

    func llmStatus() async throws -> LLMStatus { parseLLM(try await send("/llm/status")) }

    func openRouterStart() async throws -> URL {
        let j = try await send("/llm/openrouter/start", method: "POST", body: [:])
        guard let s = j["url"].string, let u = URL(string: s), u.host == "openrouter.ai" else {
            throw AgentError(status: 0, message: "The server sent an unexpected sign-in link.")
        }
        return u
    }

    func openRouterDisconnect() async throws -> LLMStatus { parseLLM(try await send("/llm/openrouter", method: "DELETE")) }
}

@MainActor
final class ModelLoginModel: ObservableObject {
    enum Phase: Equatable {
        case loading
        case ready(LLMStatus)
        /// The browser is open; the app is watching for the server to report the sign-in.
        case waiting
        case failed(String)
        /// An older agent without the endpoints.
        case unsupported
    }

    @Published private(set) var phase: Phase = .loading
    private let api: any ModelLoginAPI
    private let open: @MainActor (URL) -> Void
    private let sleep: @Sendable (TimeInterval) async -> Void
    private let pollEvery: TimeInterval
    private let maxPolls: Int
    private var task: Task<Void, Never>?

    init(api: any ModelLoginAPI, open: @escaping @MainActor (URL) -> Void,
         pollEvery: TimeInterval = 2, maxPolls: Int = 300,
         sleep: @escaping @Sendable (TimeInterval) async -> Void = { try? await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) }) {
        self.api = api
        self.open = open
        self.pollEvery = pollEvery
        self.maxPolls = maxPolls
        self.sleep = sleep
    }

    func load() async {
        // A 404 can come from the tunnel while the agent restarts, not only from an old agent. Look a
        // couple more times before telling the person to update.
        for attempt in 0..<3 {
            do { phase = .ready(try await api.llmStatus()); return }
            catch let e as AgentError where e.status == 404 {
                if attempt < 2 { await sleep(2); continue }
                phase = .unsupported
            } catch { phase = .failed(error.localizedDescription) }
            return
        }
    }

    func signIn() async {
        task?.cancel()
        do {
            let url = try await api.openRouterStart()
            phase = .waiting
            open(url)
        } catch {
            phase = .failed(error.localizedDescription)
            return
        }
        let t = Task { [weak self] in
            guard let self else { return }
            await self.pollUntilSignedIn()
        }
        task = t
        await t.value
    }

    private func pollUntilSignedIn() async {
        for _ in 0..<maxPolls {
            await sleep(pollEvery)
            if Task.isCancelled { return }
            if let s = try? await api.llmStatus(), s.provider == "openrouter" {
                phase = .ready(s)
                return
            }
        }
        phase = .failed("The sign-in did not finish. Try again.")
    }

    func cancel() {
        task?.cancel()
        Task { await load() }
    }

    func disconnect() async {
        do { phase = .ready(try await api.openRouterDisconnect()) }
        catch { phase = .failed(error.localizedDescription) }
    }
}

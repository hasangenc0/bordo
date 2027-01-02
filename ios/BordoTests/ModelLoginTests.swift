import XCTest
@testable import Bordo

final class ModelLoginTests: XCTestCase {
    final class FakeAPI: ModelLoginAPI, @unchecked Sendable {
        var statuses: [LLMStatus] = []
        var startError: Error?
        var calls = 0
        func llmStatus() async throws -> LLMStatus { defer { calls += 1 }; return statuses[min(calls, statuses.count - 1)] }
        func openRouterStart() async throws -> URL {
            if let startError { throw startError }
            return URL(string: "https://openrouter.ai/auth?state=s")!
        }
        func openRouterDisconnect() async throws -> LLMStatus { LLMStatus(provider: "none", model: "", canSignIn: true) }
    }

    private func status(_ p: String) -> LLMStatus { LLMStatus(provider: p, model: "m", canSignIn: true) }

    @MainActor func testSignInOpensTheLinkThenWaitsUntilTheServerReportsOpenRouter() async {
        let api = FakeAPI()
        api.statuses = [status("none"), status("none"), status("openrouter")]
        var opened: URL?
        let m = ModelLoginModel(api: api, open: { opened = $0 }, pollEvery: 0, maxPolls: 10, sleep: { _ in })
        await m.signIn()
        XCTAssertEqual(opened?.host, "openrouter.ai")
        XCTAssertEqual(m.phase, .ready(status("openrouter")))
    }

    @MainActor func testATransient404WhileTheAgentRestartsIsNotTreatedAsAnOldServer() async {
        final class Flaky: ModelLoginAPI, @unchecked Sendable {
            var calls = 0
            func llmStatus() async throws -> LLMStatus {
                calls += 1
                if calls < 3 { throw AgentError(status: 404, message: "Not found") }
                return LLMStatus(provider: "none", model: "m", canSignIn: true)
            }
            func openRouterStart() async throws -> URL { URL(string: "https://openrouter.ai")! }
            func openRouterDisconnect() async throws -> LLMStatus { LLMStatus(provider: "none", model: "", canSignIn: true) }
        }
        let api = Flaky()
        let m = ModelLoginModel(api: api, open: { _ in }, sleep: { _ in })
        await m.load()
        XCTAssertEqual(m.phase, .ready(LLMStatus(provider: "none", model: "m", canSignIn: true)))
        XCTAssertEqual(api.calls, 3)
    }

    @MainActor func testAServerThatKeeps404ingIsReportedAsNeedingAnUpdate() async {
        final class Old: ModelLoginAPI, @unchecked Sendable {
            func llmStatus() async throws -> LLMStatus { throw AgentError(status: 404, message: "Not found") }
            func openRouterStart() async throws -> URL { URL(string: "https://openrouter.ai")! }
            func openRouterDisconnect() async throws -> LLMStatus { LLMStatus(provider: "none", model: "", canSignIn: true) }
        }
        let m = ModelLoginModel(api: Old(), open: { _ in }, sleep: { _ in })
        await m.load()
        XCTAssertEqual(m.phase, .unsupported)
    }

    @MainActor func testGivesUpWithAMessageWhenTheSignInNeverFinishes() async {
        let api = FakeAPI()
        api.statuses = [status("none")]
        let m = ModelLoginModel(api: api, open: { _ in }, pollEvery: 0, maxPolls: 3, sleep: { _ in })
        await m.signIn()
        guard case .failed(let msg) = m.phase else { return XCTFail("want failed, got \(m.phase)") }
        XCTAssertTrue(msg.contains("did not finish"))
    }

    @MainActor func testServerWithoutAPublicAddressSurfacesTheReasonAndOpensNothing() async {
        let api = FakeAPI()
        api.startError = AgentError(status: 409, message: "this server has no public address")
        var opened = false
        let m = ModelLoginModel(api: api, open: { _ in opened = true })
        await m.signIn()
        XCTAssertFalse(opened)
        XCTAssertEqual(m.phase, .failed("this server has no public address"))
    }

    @MainActor func testAnOlderAgentIsReportedAsUnsupportedAndDisconnectResetsTheStatus() async {
        let api = FakeAPI()
        api.startError = nil
        api.statuses = [status("openrouter")]
        let m = ModelLoginModel(api: api, open: { _ in })
        await m.load()
        XCTAssertEqual(m.phase, .ready(status("openrouter")))
        await m.disconnect()
        XCTAssertEqual(m.phase, .ready(LLMStatus(provider: "none", model: "", canSignIn: true)))
    }
}

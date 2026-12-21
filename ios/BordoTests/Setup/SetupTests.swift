import XCTest
@testable import Bordo

final class SetupLogicTests: XCTestCase {
    func testSubdomainValidation() {
        XCTAssertNil(SetupLogic.subdomainIssue("agent"))
        XCTAssertNil(SetupLogic.subdomainIssue("my-agent-2"))
        XCTAssertNil(SetupLogic.subdomainIssue(" Agent "))
        XCTAssertNil(SetupLogic.subdomainIssue(String(repeating: "a", count: 63)))
        XCTAssertEqual(SetupLogic.subdomainIssue(""), .empty)
        XCTAssertEqual(SetupLogic.subdomainIssue("   "), .empty)
        XCTAssertEqual(SetupLogic.subdomainIssue(String(repeating: "a", count: 64)), .tooLong)
        XCTAssertEqual(SetupLogic.subdomainIssue("my agent"), .badCharacter)
        XCTAssertEqual(SetupLogic.subdomainIssue("a.b"), .badCharacter)
        XCTAssertEqual(SetupLogic.subdomainIssue("agént"), .badCharacter)
        XCTAssertEqual(SetupLogic.subdomainIssue("-agent"), .edgeHyphen)
        XCTAssertEqual(SetupLogic.subdomainIssue("agent-"), .edgeHyphen)
    }

    func testHostnameComposition() {
        XCTAssertEqual(SetupLogic.hostname(subdomain: "Agent", zone: "Example.com"), "agent.example.com")
        XCTAssertNil(SetupLogic.hostname(subdomain: "-x", zone: "example.com"))
        XCTAssertNil(SetupLogic.hostname(subdomain: "agent", zone: " "))
    }

    func testTokenSanitising() {
        XCTAssertEqual(SetupLogic.sanitizeToken("  abc123\n"), "abc123")
        XCTAssertEqual(SetupLogic.sanitizeToken("abc\r\n def\tghi"), "abcdefghi")
        XCTAssertFalse(SetupLogic.canSubmitSecret(" \n "))
        XCTAssertTrue(SetupLogic.canSubmitSecret(" x "))
    }

    func testStepNumbers() {
        XCTAssertNil(SetupLogic.stepNumber(.welcome))
        XCTAssertEqual(SetupLogic.stepNumber(.cloudflareSignIn), 1)
        XCTAssertEqual(SetupLogic.stepNumber(.chooseDomain(zones: [])), 2)
        XCTAssertEqual(SetupLogic.stepNumber(.hetznerToken), 3)
        XCTAssertEqual(SetupLogic.stepNumber(.llmKey), 4)
        XCTAssertEqual(SetupLogic.stepLabel(.provisioning(SetupProgress(label: "", fraction: 0))), "Step 5 of 5")
        XCTAssertNil(SetupLogic.stepNumber(.done(serverName: "x")))
        XCTAssertNil(SetupLogic.stepLabel(.failed(SetupFailure(title: "", message: "", canRetry: false))))
    }

    func testPercentText() {
        XCTAssertEqual(SetupLogic.percentText(0.376), "38%")
        XCTAssertEqual(SetupLogic.percentText(-1), "0%")
        XCTAssertEqual(SetupLogic.percentText(2), "100%")
    }
}

@MainActor
final class FakeSetupModelTests: XCTestCase {
    func testHappyPath() async {
        let m = FakeServerSetupModel()
        m.start()
        XCTAssertEqual(m.step, .cloudflareSignIn)
        await m.signInWithCloudflare()
        guard case .chooseDomain(let zones) = m.step else { return XCTFail("expected domain step") }
        m.chooseDomain(zones[0], subdomain: "agent")
        XCTAssertEqual(m.step, .hetznerToken)
        XCTAssertEqual(m.hostnamePreview, "agent.example.com")
        await m.submitHetznerToken("tok")
        XCTAssertEqual(m.step, .llmKey)
        await m.submitLLM(provider: .anthropic, key: "k")
        guard case .provisioning = m.step else { return XCTFail("expected provisioning") }
        m.advanceProvisioning(label: "Almost there", fraction: 0.9)
        XCTAssertEqual(m.step, .provisioning(SetupProgress(label: "Almost there", fraction: 0.9)))
        m.advanceProvisioning(label: "", fraction: 1)
        XCTAssertEqual(m.step, .done(serverName: "agent.example.com"))
    }

    func testFailureThenRetry() async {
        let m = FakeServerSetupModel(step: .hetznerToken)
        let f = SetupFailure(title: "No", message: "Bad token", canRetry: true)
        m.failOnToken = f
        await m.submitHetznerToken("x")
        XCTAssertEqual(m.step, .failed(f))
        m.failOnToken = nil
        await m.retry()
        XCTAssertEqual(m.step, .hetznerToken)
        XCTAssertEqual(m.calls, ["token:1", "retry"])
    }

    func testSignInAndLLMFailures() async {
        let f = SetupFailure(title: "t", message: "m", canRetry: false)
        let a = FakeServerSetupModel(step: .cloudflareSignIn); a.failOnSignIn = f
        await a.signInWithCloudflare()
        XCTAssertEqual(a.step, .failed(f))
        let b = FakeServerSetupModel(step: .llmKey); b.failOnLLM = f
        await b.submitLLM(provider: .deepseek, key: "k")
        XCTAssertEqual(b.step, .failed(f))
    }

    func testCancel() async {
        let m = FakeServerSetupModel(step: .hetznerToken)
        await m.cancel()
        XCTAssertTrue(m.cancelled)
    }

    func testRemovalSuccessAndFailure() async {
        let ok = FakeServerRemovalModel()
        await ok.remove()
        XCTAssertEqual(ok.step, .done)
        let bad = FakeServerRemovalModel()
        let f = SetupFailure(title: "t", message: "m", canRetry: true)
        bad.failure = f
        await bad.remove()
        XCTAssertEqual(bad.step, .failed(f))
        XCTAssertEqual(bad.calls, ["remove"])
    }

    func testProviderCopy() {
        for p in LLMProvider.allCases {
            XCTAssertFalse(p.guidance.isEmpty)
            XCTAssertEqual(p.keyURL.scheme, "https")
        }
    }
}

import XCTest
@testable import Bordo

final class ResearchProgressTests: XCTestCase {
    private func card(_ status: ToolActivity.Status = .running) -> ChatMessage {
        ChatMessage(id: "t1", role: .assistant, content: "", tool: ToolActivity(name: "deep_research", input: .null, status: status))
    }

    func testStageAndCountersUpdateOneCard() {
        var m = [card()]
        XCTAssertTrue(ResearchProgress.absorb("↳ deep_research: searching 5 sub-questions", into: &m))
        XCTAssertTrue(ResearchProgress.absorb("↳ web_search (Go MCP SDKs)", into: &m))
        XCTAssertTrue(ResearchProgress.absorb("↳ web_search (pricing)", into: &m))
        XCTAssertTrue(ResearchProgress.absorb("↳ http_fetch (pricing)", into: &m))
        XCTAssertEqual(m.count, 1)
        XCTAssertEqual(ResearchProgress.summary(m[0].tool!), "searching 5 sub-questions · 2 searches · 1 page read")
    }

    func testIgnoredWithoutARunningResearchCard() {
        var none: [ChatMessage] = []
        XCTAssertFalse(ResearchProgress.absorb("↳ web_search (x)", into: &none))
        var finished = [card(.done)]
        XCTAssertFalse(ResearchProgress.absorb("↳ web_search (x)", into: &finished))
    }

    func testOrdinaryToolCallsAreNotAbsorbed() {
        var m = [card()]
        XCTAssertFalse(ResearchProgress.absorb("web_search", into: &m))
        XCTAssertEqual(ResearchProgress.summary(m[0].tool!), "")
    }
}

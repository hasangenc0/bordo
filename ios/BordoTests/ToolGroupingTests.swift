import XCTest
@testable import Bordo

final class ToolGroupingTests: XCTestCase {
    private func tool(_ name: String, _ status: ToolActivity.Status = .done, id: String) -> ChatMessage {
        ChatMessage(id: id, role: .assistant, content: "", tool: ToolActivity(name: name, input: .null, status: status))
    }
    private func text(_ s: String, id: String, role: ChatMessage.Role = .assistant) -> ChatMessage {
        ChatMessage(id: id, role: role, content: s)
    }

    func testTwentyReadsBecomeOneLineBetweenThePromptAndTheReply() {
        var msgs = [text("build it", id: "u1", role: .user)]
        msgs += (0..<20).map { tool("code_read_file", id: "t\($0)") }
        msgs.append(text("done", id: "a1"))
        let items = ToolGrouping.items(msgs)
        XCTAssertEqual(items.count, 3)
        guard case .tools(_, let group) = items[1] else { return XCTFail("expected a group, got \(items[1])") }
        XCTAssertEqual(group.count, 20)
    }

    func testALoneCallStaysAsItIs() {
        let items = ToolGrouping.items([tool("code_read_file", id: "t1"), text("ok", id: "a1")])
        XCTAssertEqual(items.count, 2)
        if case .tools = items[0] { XCTFail("a single call must not be folded") }
    }

    func testActionsThatChangeThingsStayVisibleAndSplitTheGroups() {
        let msgs = [tool("code_read_file", id: "1"), tool("code_search", id: "2"),
                    tool("deploy", id: "3"),
                    tool("code_read_file", id: "4"), tool("code_read_file", id: "5")]
        let items = ToolGrouping.items(msgs)
        XCTAssertEqual(items.count, 3)
        guard case .tools(_, let a) = items[0], case .message(let d) = items[1], case .tools(_, let b) = items[2] else { return XCTFail("\(items)") }
        XCTAssertEqual(a.count, 2)
        XCTAssertEqual(d.tool?.name, "deploy")
        XCTAssertEqual(b.count, 2)
    }

    func testTextBetweenCallsSplitsTheRuns() {
        let items = ToolGrouping.items([tool("a", id: "1"), tool("b", id: "2"), text("so far", id: "x"), tool("c", id: "3"), tool("d", id: "4")])
        XCTAssertEqual(items.count, 3)
    }

    func testGroupIDsAreStableWhileTheRunGrows() {
        let a = ToolGrouping.items([tool("a", .running, id: "1"), tool("b", .running, id: "2")])
        let b = ToolGrouping.items([tool("a", id: "1"), tool("b", id: "2"), tool("c", .running, id: "3")])
        XCTAssertEqual(a[0].id, b[0].id, "the row must keep its identity as calls are added, or the list flickers")
    }

    func testUsageFromTheDoneFrame() throws {
        let json = JSON.object(["input_tokens": .number(10_377), "output_tokens": .number(1_240), "cache_read_tokens": .number(2_000),
                                "model_calls": .number(3), "tool_calls": .number(8), "seconds": .number(41.2)])
        let u = try XCTUnwrap(TurnUsage(json: json))
        XCTAssertEqual(u.summary, "12k in · 1.2k out · 8 tool calls · 41s")
        XCTAssertNil(TurnUsage(json: .null), "a turn that made no model call has no usage")
    }

    func testCompactNumbers() {
        XCTAssertEqual(TurnUsage.compact(999), "999")
        XCTAssertEqual(TurnUsage.compact(1_200), "1.2k")
        XCTAssertEqual(TurnUsage.compact(1_000), "1k")
        XCTAssertEqual(TurnUsage.compact(48_900), "49k")
        XCTAssertEqual(TurnUsage.compact(1_500_000), "1.5M")
    }
}

import XCTest
@testable import Bordo

final class ChatLogicTests: XCTestCase {
    private var cal: Calendar { var c = Calendar(identifier: .gregorian); c.timeZone = TimeZone(identifier: "UTC")!; return c }
    private let now = ISO8601DateFormatter().date(from: "2026-11-20T15:00:00Z")!

    private func chat(_ id: String, _ title: String, daysAgo: Int?, hours: Double = 0) -> ChatSession {
        var j: [String: JSON] = ["id": .string(id), "title": .string(title)]
        if let d = daysAgo {
            let date = now.addingTimeInterval(-Double(d) * 86_400 - hours * 3600)
            j["updated_at"] = .string(ISO8601DateFormatter().string(from: date))
        }
        return ChatSession(json: .object(j))
    }

    func testChatsAreGroupedByAgeNewestFirst() {
        let chats = [
            chat("old", "Old", daysAgo: 90),
            chat("today", "Today", daysAgo: 0),
            chat("yday", "Yesterday", daysAgo: 1),
            chat("week", "Week", daysAgo: 5),
            chat("month", "Month", daysAgo: 20),
            chat("none", "No date", daysAgo: nil),
        ]
        let s = ChatGrouping.sections(chats, now: now, calendar: cal)
        XCTAssertEqual(s.map(\.title), ["Today", "Yesterday", "Previous 7 days", "Previous 30 days", "Earlier"])
        XCTAssertEqual(s.last?.chats.map(\.id), ["old", "none"], "undated chats sort last, inside Earlier")
    }

    func testEmptyBucketsAreOmitted() {
        let s = ChatGrouping.sections([chat("a", "A", daysAgo: 0)], now: now, calendar: cal)
        XCTAssertEqual(s.map(\.title), ["Today"])
        XCTAssertTrue(ChatGrouping.sections([], now: now, calendar: cal).isEmpty)
    }

    func testSearchMatchesTitlesIgnoringCase() {
        let chats = [chat("1", "Deploy hello-api", daysAgo: 0), chat("2", "Region setup", daysAgo: 0), chat("3", "", daysAgo: 0)]
        XCTAssertEqual(ChatGrouping.filter(chats, query: "  DEPLOY ").map(\.id), ["1"])
        XCTAssertEqual(ChatGrouping.filter(chats, query: "").count, 3)
        XCTAssertEqual(ChatGrouping.filter(chats, query: "new chat").map(\.id), ["3"], "untitled chats match their shown title")
    }

    func testTranscriptKeepsDialogueOnly() {
        let msgs = [
            ChatMessage(id: "1", role: .user, content: "deploy it"),
            ChatMessage(id: "2", role: .assistant, content: "", tool: ToolActivity(name: "deploy", input: .null, status: .done)),
            ChatMessage(id: "3", role: .assistant, content: "boom", isError: true),
            ChatMessage(id: "4", role: .assistant, content: "  Deployed to eu.  "),
        ]
        XCTAssertEqual(Transcript.markdown(title: "Ship", messages: msgs), "# Ship\n\n**You:**\ndeploy it\n\n**Bordo:**\nDeployed to eu.")
    }

    func testGreetingByHour() {
        XCTAssertEqual(Greeting.text(hour: 8), "Good morning")
        XCTAssertEqual(Greeting.text(hour: 13), "Good afternoon")
        XCTAssertEqual(Greeting.text(hour: 19), "Good evening")
        XCTAssertEqual(Greeting.text(hour: 2), "Hello")
    }

    @MainActor func testStatusLineNamesTheRunningToolAndReplyBarGoesOnLastReply() {
        let vm = ChatViewModel(client: AgentClient(port: 1, token: ""))
        func f(_ s: String) -> ChatFrame { let j = JSON.parse(s)!; return ChatFrame(kind: ChatFrame.Kind(rawValue: j["type"].str)!, json: j) }
        XCTAssertNil(vm.statusLine)
        vm.handle(f(#"{"type":"message","content":"On it."}"#))
        vm.handle(f(#"{"type":"tool_call","tool_name":"code_read_file","input":{"path":"Dockerfile"}}"#))
        XCTAssertEqual(vm.statusLine, "Reading Dockerfile")
        vm.handle(f(#"{"type":"tool_result","tool_name":"code_read_file","data":{}}"#))
        XCTAssertNil(vm.statusLine, "nothing running once the call returns")
        vm.handle(f(#"{"type":"message","content":"All done."}"#))
        XCTAssertEqual(vm.messages.first { $0.id == vm.lastReplyID }?.content, "All done.")
    }

    @MainActor func testUserIndexCountsOnlyUserMessagesSoToolCardsDontShiftIt() {
        let vm = ChatViewModel(client: AgentClient(port: 1, token: ""))
        func f(_ s: String) -> ChatFrame { let j = JSON.parse(s)!; return ChatFrame(kind: ChatFrame.Kind(rawValue: j["type"].str)!, json: j) }
        vm.handle(f(#"{"type":"history","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"r1"},{"role":"user","content":"two"},{"role":"assistant","content":"r2"}]}"#))
        // Tool cards and mid-turn notes are never stored by the agent, so they must not count.
        vm.handle(f(#"{"type":"tool_call","tool_name":"deploy","input":{}}"#))
        vm.handle(f(#"{"type":"message","content":"working"}"#))
        let users = vm.messages.filter { $0.role == .user }
        XCTAssertEqual(users.map { vm.userIndex(of: $0.id) }, [0, 1])
        XCTAssertNil(vm.userIndex(of: vm.messages[1].id), "assistant messages have no user index")
        XCTAssertNil(vm.userIndex(of: "missing"))
    }
}

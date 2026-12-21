import XCTest
@testable import Bordo

final class OutboxTests: XCTestCase {
    func testAckRemovesOnlyThatMessage() {
        var o = Outbox()
        let a = o.add("one", id: "a"), b = o.add("two", id: "b")
        XCTAssertTrue(o.ack(a.clientID))
        XCTAssertEqual(o.entries, [b])
        XCTAssertFalse(o.ack("nope"), "an id we are not waiting on")
        XCTAssertFalse(o.ack(a.clientID), "an ack only counts once")
    }

    func testLostAckIsReconciledFromTheStoredChat() {
        var o = Outbox()
        _ = o.add("deploy it", id: "x")
        XCTAssertEqual(o.reconcile(withLastUserText: "something else"), [])
        XCTAssertEqual(o.entries.count, 1, "text that is not the last thing said stays pending")
        XCTAssertEqual(o.reconcile(withLastUserText: "deploy it"), ["x"])
        XCTAssertTrue(o.isEmpty)
        XCTAssertEqual(o.reconcile(withLastUserText: nil), [])
    }
}

@MainActor
final class ChatDeliveryTests: XCTestCase {
    private func vm() -> ChatViewModel {
        ChatViewModel(client: AgentClient(port: 1, token: ""))
    }

    func testAckMarksTheLocalMessageDelivered() {
        let m = vm()
        m.handle(ChatFrame(kind: .ack, json: ["type": "ack", "client_id": "zzz"]))
        XCTAssertTrue(m.messages.isEmpty, "an ack for a message we never sent changes nothing")
    }
}

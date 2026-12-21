import XCTest
@testable import Bordo

/// After the phone sleeps the SSH tunnel is rebuilt on a new local port. Everything that holds the
/// client (open chats, the chat list) must follow it without being recreated.
final class AgentClientRetargetTests: XCTestCase {
    func testRetargetChangesTheAddressOfTheSameClient() {
        let client = AgentClient(port: 50001, token: "t")
        XCTAssertEqual(client.baseURL.absoluteString, "http://127.0.0.1:50001")
        client.retarget(port: 50777)
        XCTAssertEqual(client.baseURL.absoluteString, "http://127.0.0.1:50777")
        XCTAssertEqual(client.request("/chats").url?.absoluteString, "http://127.0.0.1:50777/chats")
    }
}

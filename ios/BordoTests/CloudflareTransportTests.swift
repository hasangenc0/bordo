import XCTest
@testable import Bordo

/// A server can be reached over plain https when its agent is published behind Cloudflare Access:
/// no SSH, no open ports. These pin the profile, the headers and the socket address.
final class CloudflareTransportTests: XCTestCase {
    func testProfilesSavedBeforeTheTransportExistedStillLoadAsSSH() throws {
        let old = #"{"id":"8F0B2E2A-6F4D-4B52-9C77-0A5B1E0C1D11","name":"home","host":"203.0.113.9","sshPort":22,"username":"root","auth":"SSH key","agentPort":7402}"#
        let p = try JSONDecoder().decode(ServerProfile.self, from: Data(old.utf8))
        XCTAssertEqual(p.transport, .ssh)
        XCTAssertEqual(p.host, "203.0.113.9")
        XCTAssertEqual(p.username, "root")
        XCTAssertEqual(p.agentPort, 7402)
        XCTAssertTrue(p.isComplete)
    }

    func testAnHTTPSProfileSurvivesARoundTrip() throws {
        var p = ServerProfile()
        p.transport = .https
        p.url = "https://agent.example.com/"
        let back = try JSONDecoder().decode(ServerProfile.self, from: try JSONEncoder().encode(p))
        XCTAssertEqual(back.transport, .https)
        XCTAssertEqual(back.baseURL?.absoluteString, "https://agent.example.com")
        XCTAssertEqual(back.id, p.id)
    }

    func testOnlyAnHTTPSAddressIsUsable() {
        var p = ServerProfile()
        p.transport = .https
        for bad in ["", "agent.example.com", "http://agent.example.com", "ftp://x.com", "https://"] {
            p.url = bad
            XCTAssertFalse(p.isComplete, bad)
        }
        p.url = "  https://agent.example.com  "
        XCTAssertTrue(p.isComplete)
        XCTAssertEqual(p.displayName, "agent.example.com")
    }

    func testAnHTTPSProfileNeedsNoSSHDetails() {
        var p = ServerProfile()
        p.transport = .https
        p.url = "https://agent.example.com"
        XCTAssertTrue(p.host.isEmpty && p.username.isEmpty)
        XCTAssertTrue(p.isComplete)
    }

    func testAccessHeadersNeedBothHalves() {
        var s = ServerSecrets()
        XCTAssertTrue(s.accessHeaders.isEmpty)
        s.accessID = "id.access"
        XCTAssertTrue(s.accessHeaders.isEmpty)
        s.accessSecret = " secret \n"
        XCTAssertEqual(s.accessHeaders, ["CF-Access-Client-Id": "id.access", "CF-Access-Client-Secret": "secret"])
    }

    func testRequestsCarryTheAgentTokenAndTheAccessToken() {
        let c = AgentClient(baseURL: URL(string: "https://agent.example.com")!, token: "tok",
                            extraHeaders: ["CF-Access-Client-Id": "i", "CF-Access-Client-Secret": "s"])
        let r = c.request("/chats")
        XCTAssertEqual(r.url?.absoluteString, "https://agent.example.com/chats")
        XCTAssertEqual(r.value(forHTTPHeaderField: "Authorization"), "Bearer tok")
        XCTAssertEqual(r.value(forHTTPHeaderField: "CF-Access-Client-Id"), "i")
        XCTAssertEqual(r.value(forHTTPHeaderField: "CF-Access-Client-Secret"), "s")
    }

    func testTheTunnelClientSendsNoAccessHeaders() {
        let r = AgentClient(port: 50001, token: "").request("/healthz")
        XCTAssertNil(r.value(forHTTPHeaderField: "Authorization"))
        XCTAssertNil(r.value(forHTTPHeaderField: "CF-Access-Client-Id"))
    }

    func testTheSocketUsesTLSForHTTPSAndNeverPutsTheTokenInTheURL() {
        let wss = ChatSocket.url(base: URL(string: "https://agent.example.com")!, chatID: "abc")
        XCTAssertEqual(wss.absoluteString, "wss://agent.example.com/ws/chat?chat_id=abc")
        let ws = ChatSocket.url(base: URL(string: "http://127.0.0.1:50001")!, chatID: "abc")
        XCTAssertEqual(ws.absoluteString, "ws://127.0.0.1:50001/ws/chat?chat_id=abc")
        XCTAssertFalse(wss.absoluteString.contains("token"))
    }

    func testRetargetStillWorksForTheTunnel() {
        let c = AgentClient(port: 50001, token: "t")
        c.retarget(port: 50002)
        XCTAssertEqual(c.baseURL.absoluteString, "http://127.0.0.1:50002")
    }
}

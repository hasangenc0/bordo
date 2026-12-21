import XCTest
@testable import Bordo

final class HetznerClientTests: XCTestCase {
    private func json(_ status: Int, _ s: String) -> HTTPResponse { HTTPResponse(status: status, body: Data(s.utf8)) }
    private func client(_ stub: StubTransport) -> HetznerClient { HetznerClient(transport: stub, token: "HZ-SECRET") }
    private func bodyOf(_ r: HTTPRequest) -> [String: Any] { try! JSONSerialization.jsonObject(with: r.body!) as! [String: Any] }

    func testValidateTokenUsesBearerAndMapsInvalid() async throws {
        let ok = StubTransport { _ in self.json(200, #"{"servers":[]}"#) }
        try await client(ok).validateToken()
        XCTAssertEqual(ok.requests[0].headers["Authorization"], "Bearer HZ-SECRET")
        XCTAssertEqual(ok.requests[0].url.absoluteString, "https://api.hetzner.cloud/v1/servers?per_page=1")

        let bad = StubTransport { _ in self.json(401, #"{"error":{"code":"unauthorized","message":"unable to authenticate"}}"#) }
        do { try await client(bad).validateToken(); XCTFail() } catch let e as HetznerError {
            XCTAssertEqual(e, .invalidToken)
            XCTAssertFalse(e.localizedDescription.contains("HZ-SECRET"))
        }
    }

    func testCreateFirewallHasNoInboundRules() async throws {
        let stub = StubTransport { _ in self.json(201, #"{"firewall":{"id":7,"name":"s-fw","labels":{"managed-by":"bordo-app"}}}"#) }
        let fw = try await client(stub).createFirewall(name: "s-fw", labels: HetznerClient.ownLabels(serverName: "s"))
        XCTAssertEqual(fw.id, 7)
        let b = bodyOf(stub.requests[0])
        XCTAssertEqual((b["rules"] as! [Any]).count, 0)
        XCTAssertEqual((b["labels"] as! [String: String])["managed-by"], "bordo-app")
        XCTAssertEqual(b["name"] as? String, "s-fw")
    }

    func testCreateServerPayload() async throws {
        let stub = StubTransport { _ in self.json(201, #"{"server":{"id":42,"name":"s","status":"initializing","labels":{},"public_net":{"ipv4":{"ip":"1.2.3.4"}}}}"#) }
        let spec = HetznerServerSpec(name: "s", userData: "#cloud-config\n", firewallID: 7,
                                     labels: ["bordo-owner": "app", "bordo-cf-host": "agent.example.com"])
        let s = try await client(stub).createServer(spec)
        XCTAssertEqual(s, HetznerServer(id: 42, name: "s", status: "initializing", ipv4: "1.2.3.4", labels: [:]))
        let b = bodyOf(stub.requests[0])
        XCTAssertEqual(b["server_type"] as? String, "cx23")
        XCTAssertEqual(b["image"] as? String, "ubuntu-24.04")
        XCTAssertEqual(b["location"] as? String, "fsn1")
        XCTAssertEqual(b["user_data"] as? String, "#cloud-config\n")
        XCTAssertEqual((b["public_net"] as! [String: Bool]), ["enable_ipv4": true, "enable_ipv6": true])
        XCTAssertEqual((b["firewalls"] as! [[String: Int]]), [["firewall": 7]])
        XCTAssertEqual(b["start_after_create"] as? Bool, true)
    }

    func testLabelValuesOver63CharactersRejectedBeforeSending() async {
        let stub = StubTransport { _ in self.json(500, "{}") }
        let spec = HetznerServerSpec(name: "s", userData: "", firewallID: 1, labels: ["bordo-cf-host": String(repeating: "a", count: 64)])
        do { _ = try await client(stub).createServer(spec); XCTFail() } catch let e as HetznerError {
            if case .invalidLabel = e {} else { XCTFail("\(e)") }
        } catch { XCTFail("\(error)") }
        XCTAssertTrue(stub.requests.isEmpty)
        XCTAssertTrue(HetznerClient.isValidLabelValue(String(repeating: "a", count: 63)))
        XCTAssertFalse(HetznerClient.isValidLabelValue("-bad"))
        XCTAssertFalse(HetznerClient.isValidLabelValue("has space"))
    }

    func testErrorMapping() {
        func code(_ status: Int, _ c: String) -> HetznerError {
            HetznerClient.error(status: status, body: Data(#"{"error":{"code":"\#(c)","message":"m"}}"#.utf8))
        }
        XCTAssertEqual(code(403, "resource_limit_exceeded"), .resourceLimit("m"))
        XCTAssertEqual(code(423, "locked"), .locked)
        XCTAssertEqual(code(412, "resource_unavailable"), .unavailable("m"))
        XCTAssertEqual(code(412, "placement_error"), .unavailable("m"))
        XCTAssertEqual(code(409, "uniqueness_error"), .nameTaken)
        XCTAssertEqual(code(409, "resource_in_use"), .inUse)
        XCTAssertEqual(code(429, "rate_limit_exceeded"), .rateLimited)
        XCTAssertEqual(code(403, "forbidden"), .forbidden)
        XCTAssertEqual(code(404, "not_found"), .notFound)
        XCTAssertEqual(code(500, "server_error"), .api(status: 500, code: "server_error", message: "m"))
        XCTAssertEqual(HetznerClient.error(status: 502, body: Data("<html>".utf8)), .api(status: 502, code: "", message: "bad gateway"))
        XCTAssertTrue(HetznerError.locked.isTransient)
        XCTAssertFalse(HetznerError.invalidToken.isTransient)
        for e in [HetznerError.invalidToken, .forbidden, .resourceLimit("x"), .locked, .unavailable("x"), .nameTaken, .inUse, .rateLimited] {
            XCTAssertFalse((e.errorDescription ?? "").isEmpty)
        }
    }

    func testDeletesTolerate404() async throws {
        let stub = StubTransport { _ in self.json(404, #"{"error":{"code":"not_found","message":"gone"}}"#) }
        try await client(stub).deleteServer(id: 1)
        try await client(stub).deleteFirewall(id: 2)
        let g = try await client(stub).getServer(id: 3)
        XCTAssertNil(g)
        XCTAssertEqual(stub.requests.map { "\($0.method) \($0.url.path)" }, ["DELETE /v1/servers/1", "DELETE /v1/firewalls/2", "GET /v1/servers/3"])
    }

    func testFindByNameQuery() async throws {
        let stub = StubTransport { r in
            r.url.path.hasSuffix("servers") ? self.json(200, #"{"servers":[{"id":1,"name":"a b","status":"running","labels":{"x":"y"}}]}"#)
                                            : self.json(200, #"{"firewalls":[]}"#)
        }
        let s = try await client(stub).findServer(name: "a b")
        XCTAssertEqual(s?.id, 1)
        XCTAssertEqual(s?.labels, ["x": "y"])
        XCTAssertEqual(stub.requests[0].url.query, "name=a%20b")
        let fw = try await client(stub).findFirewall(name: "a")
        XCTAssertNil(fw)
    }

    @MainActor func testServerAndFirewallNames() {
        XCTAssertEqual(HetznerClient.firewallName(for: "bordo-x"), "bordo-x-fw")
        XCTAssertEqual(ServerSetupCoordinator.serverName(for: "agent.example.com"), "bordo-agent-example-com")
        XCTAssertLessThanOrEqual(ServerSetupCoordinator.serverName(for: String(repeating: "a", count: 90) + ".com").count, 60)
    }
}

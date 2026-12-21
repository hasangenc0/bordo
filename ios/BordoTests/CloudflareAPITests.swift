import XCTest
@testable import Bordo

final class CloudflareAPITests: XCTestCase {
    private func ok(_ result: String) -> HTTPResponse {
        HTTPResponse(status: 200, body: Data(#"{"success":true,"errors":[],"result":\#(result)}"#.utf8))
    }
    private func fail(_ status: Int, _ msg: String = "nope") -> HTTPResponse {
        HTTPResponse(status: status, body: Data(#"{"success":false,"errors":[{"code":1,"message":"\#(msg)"}],"result":null}"#.utf8))
    }
    private func api(_ stub: StubTransport) -> CloudflareAPI { CloudflareAPI(transport: stub, accessToken: { "TOK" }) }
    private func summary(_ s: StubTransport) -> [String] {
        s.requests.map { "\($0.method) \($0.url.path)" }
    }

    func testListZonesAuthAndDecode() async throws {
        let stub = StubTransport { _ in self.ok(#"[{"id":"z1","name":"a.com","account":{"id":"acc"}}]"#) }
        let zones = try await api(stub).listZones()
        XCTAssertEqual(zones.first?.account?.id, "acc")
        XCTAssertEqual(stub.requests[0].headers["Authorization"], "Bearer TOK")
    }

    func testEnsureTunnelCreatesAndConfigures() async throws {
        let stub = StubTransport { r in
            switch (r.method, r.url.path) {
            case ("GET", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok("[]")
            case ("POST", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok(#"{"id":"t1","name":"bordo"}"#)
            case ("PUT", "/client/v4/accounts/acc/cfd_tunnel/t1/configurations"): return self.ok("{}")
            case ("GET", "/client/v4/zones/z/dns_records"): return self.ok("[]")
            case ("POST", "/client/v4/zones/z/dns_records"): return self.ok(#"{"id":"r1","type":"CNAME"}"#)
            case ("GET", "/client/v4/accounts/acc/cfd_tunnel/t1/token"): return self.ok(#""CONN""#)
            default: return self.fail(404)
            }
        }
        let e = try await api(stub).ensureTunnel(accountID: "acc", zoneID: "z", name: "bordo", hostname: "app.a.com", service: "http://localhost:8080")
        XCTAssertEqual(e.tunnelID, "t1")
        XCTAssertEqual(e.connectorToken, "CONN")
        XCTAssertTrue(e.created)
        let post = stub.requests.first { $0.url.path.hasSuffix("dns_records") && $0.method == "POST" }!
        let body = String(decoding: post.body!, as: UTF8.self)
        XCTAssertTrue(body.contains("\"proxied\":true"))
        XCTAssertTrue(body.contains("t1.cfargotunnel.com"))
        XCTAssertFalse("\(e)".contains("CONN"))
    }

    func testEnsureTunnelReusesExisting() async throws {
        let stub = StubTransport { r in
            switch (r.method, r.url.path) {
            case ("GET", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok(#"[{"id":"t9","name":"bordo"}]"#)
            case ("PUT", _): return self.ok("{}")
            case ("GET", "/client/v4/zones/z/dns_records"):
                return self.ok(#"[{"id":"r1","type":"CNAME","content":"t9.cfargotunnel.com"}]"#)
            case ("PUT", "/client/v4/zones/z/dns_records/r1"): return self.ok("{}")
            case ("GET", _): return self.ok(#""CONN""#)
            default: return self.fail(404)
            }
        }
        let e = try await api(stub).ensureTunnel(accountID: "acc", zoneID: "z", name: "bordo", hostname: "app.a.com", service: "http://x")
        XCTAssertFalse(e.created)
        XCTAssertEqual(e.tunnelID, "t9")
        XCTAssertFalse(summary(stub).contains("POST /client/v4/accounts/acc/cfd_tunnel"))
    }

    func testForeignDNSRecordIsNotOverwrittenAndTunnelRolledBack() async {
        let stub = StubTransport { r in
            switch (r.method, r.url.path) {
            case ("GET", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok("[]")
            case ("POST", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok(#"{"id":"t1","name":"bordo"}"#)
            case ("PUT", _): return self.ok("{}")
            case ("GET", "/client/v4/zones/z/dns_records"):
                return self.ok(#"[{"id":"r1","type":"CNAME","content":"someone-else.example.com"}]"#)
            case ("DELETE", "/client/v4/accounts/acc/cfd_tunnel/t1"): return self.ok("{}")
            default: return self.fail(404)
            }
        }
        do {
            _ = try await api(stub).ensureTunnel(accountID: "acc", zoneID: "z", name: "bordo", hostname: "app.a.com", service: "http://x")
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual(error as? CloudflareAPIError, .dnsRecordNotOwned(name: "app.a.com"))
        }
        let s = summary(stub)
        XCTAssertTrue(s.contains("DELETE /client/v4/accounts/acc/cfd_tunnel/t1"))
        XCTAssertFalse(s.contains("PUT /client/v4/zones/z/dns_records/r1"))
    }

    func testReusedTunnelNotDeletedOnFailure() async {
        let stub = StubTransport { r in
            switch (r.method, r.url.path) {
            case ("GET", "/client/v4/accounts/acc/cfd_tunnel"): return self.ok(#"[{"id":"t9","name":"bordo"}]"#)
            default: return self.fail(500)
            }
        }
        do {
            _ = try await api(stub).ensureTunnel(accountID: "acc", zoneID: "z", name: "bordo", hostname: "h", service: "s")
            XCTFail()
        } catch {}
        XCTAssertFalse(stub.requests.contains { $0.method == "DELETE" })
    }

    func testMintTokenBodyAnd403Mapping() async throws {
        let stub = StubTransport { _ in self.ok(#"{"id":"i","value":"V"}"#) }
        let m = try await api(stub).mintDNSToken(name: "bordo-dns", zoneID: "zz")
        XCTAssertEqual(m.value, "V")
        XCTAssertFalse("\(m)".contains("V\u{29}x"))
        let body = String(decoding: stub.requests[0].body!, as: UTF8.self)
        XCTAssertTrue(body.contains("com.cloudflare.api.account.zone.zz"))
        XCTAssertTrue(body.contains(CloudflareAPI.dnsWriteGroup))
        XCTAssertTrue(body.contains(CloudflareAPI.zoneReadGroup))

        let denied = StubTransport { _ in self.fail(403, "forbidden") }
        do {
            _ = try await api(denied).mintDNSToken(name: "n", zoneID: "z")
            XCTFail()
        } catch { XCTAssertEqual(error as? CloudflareAPIError, .sensitiveScopeMissing) }
    }

    func testUnauthorizedMapping() async {
        let stub = StubTransport { _ in self.fail(401) }
        do { _ = try await api(stub).listZones(); XCTFail() }
        catch { XCTAssertEqual(error as? CloudflareAPIError, .unauthorized) }
    }
}

import XCTest
@testable import Bordo

final class CloudflareReconnectTests: XCTestCase {
    private func zone(_ name: String, account: String = "acc") -> CloudflareZone {
        CloudflareZone(id: "z-\(name)", name: name, account: .init(id: account, name: nil))
    }

    private func reconnector(scope: String = "dns.write user-api-tokens.write", zones: [CloudflareZone],
                             mintError: Error? = nil, sent: Box) -> CloudflareReconnector {
        CloudflareReconnector(
            signIn: { CloudflareToken(accessToken: "a", refreshToken: "r", expiresAt: .distantFuture, scope: scope) },
            listZones: { zones },
            mint: { name, zoneID, account in
                if let mintError { throw mintError }
                sent.minted = (name, zoneID, account)
                return CloudflareMintedToken(id: "t1", value: "minted-value")
            },
            sendToken: { sent.token = $0 },
            now: { Date(timeIntervalSince1970: 100) })
    }

    final class Box: @unchecked Sendable { var token: String?; var minted: (String, String, String)? }

    func testMintsForTheServersZoneAndSendsTheToken() async throws {
        let b = Box()
        try await reconnector(zones: [zone("example.com"), zone("pairagent.com", account: "acc2")], sent: b).run(hostname: "Agent.PairAgent.com")
        XCTAssertEqual(b.token, "minted-value")
        XCTAssertEqual(b.minted?.1, "z-pairagent.com")
        XCTAssertEqual(b.minted?.2, "acc2")
        XCTAssertEqual(b.minted?.0, "bordo-agent-agent.pairagent.com-100")
    }

    func testPicksTheLongestMatchingZone() {
        let z = CloudflareReconnector.zone(for: "a.b.example.com", in: [zone("example.com"), zone("b.example.com")])
        XCTAssertEqual(z?.name, "b.example.com")
        XCTAssertNil(CloudflareReconnector.zone(for: "notexample.com", in: [zone("example.com")]))
    }

    func testDeclinedPermissionStopsBeforeAnythingIsMadeOrSent() async {
        let b = Box()
        do {
            try await reconnector(scope: "dns.write", zones: [zone("example.com")], sent: b).run(hostname: "agent.example.com")
            XCTFail("should refuse")
        } catch { XCTAssertEqual(error as? CloudflareReconnectError, .permissionDeclined) }
        XCTAssertNil(b.minted); XCTAssertNil(b.token)
    }

    func testA403FromTheMintIsTreatedAsDeclined() async {
        let b = Box()
        do {
            try await reconnector(scope: "", zones: [zone("example.com")], mintError: CloudflareAPIError.sensitiveScopeMissing, sent: b).run(hostname: "agent.example.com")
            XCTFail("should refuse")
        } catch { XCTAssertEqual(error as? CloudflareReconnectError, .permissionDeclined) }
        XCTAssertNil(b.token)
    }

    func testDomainNotOnTheAccountAndUnknownHostname() async {
        let b = Box()
        do { try await reconnector(zones: [zone("other.com")], sent: b).run(hostname: "agent.example.com"); XCTFail() }
        catch { XCTAssertEqual(error as? CloudflareReconnectError, .noDomain("agent.example.com")) }
        do { try await reconnector(zones: [], sent: b).run(hostname: ""); XCTFail() }
        catch { XCTAssertEqual(error as? CloudflareReconnectError, .unknownHostname) }
        XCTAssertNil(b.token)
    }
}

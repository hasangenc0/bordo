import XCTest
@testable import Bordo

final class AgentErrorTests: XCTestCase {
    func testAGatewayErrorSaysTheServerMayBeRestarting() {
        for status in [502, 503, 504] {
            XCTAssertTrue(AgentError.fallback(status).contains("restarting"), "\(status)")
        }
        XCTAssertEqual(AgentError.fallback(418), "Request failed (418)")
    }
}

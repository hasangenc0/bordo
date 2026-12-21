import XCTest
@testable import Bordo

final class PushTests: XCTestCase {
    func testTokenIsLowercaseHex() {
        XCTAssertEqual(PushLogic.hex(Data([0x00, 0xAB, 0xff, 0x10])), "00abff10")
        XCTAssertEqual(PushLogic.hex(Data()), "")
    }

    func testRegistrationBodyCarriesTokenAndEnvironment() {
        let body = PushLogic.registrationBody(token: "abcd", sandbox: true)
        XCTAssertEqual(body["token"].string, "abcd")
        XCTAssertEqual(body["sandbox"].bool, true)
        XCTAssertEqual(PushLogic.registrationBody(token: "abcd", sandbox: false)["sandbox"].bool, false)
    }

    func testMutedKindsAreSent() {
        let body = PushLogic.registrationBody(token: "abcd", sandbox: false, mute: ["finished", "failed"])
        XCTAssertEqual(body["mute"].array.map { $0.str }, ["finished", "failed"])
    }

    func testPreferencesRoundTripThroughDefaults() {
        let before = PushKind.failed.enabled
        defer { PushKind.failed.enabled = before }
        PushKind.failed.enabled = false
        XCTAssertTrue(PushKind.muted.contains("failed"))
        PushKind.failed.enabled = true
        XCTAssertFalse(PushKind.muted.contains("failed"))
    }
}

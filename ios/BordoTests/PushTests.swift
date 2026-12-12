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
}

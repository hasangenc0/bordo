import XCTest
@testable import Bordo

final class PairingClientTests: XCTestCase {
    private let base = URL(string: "https://agent.example.com")!
    private func client(_ status: Int, _ body: String) -> (PairingClient, StubTransport) {
        let s = StubTransport { _ in HTTPResponse(status: status, body: Data(body.utf8)) }
        return (PairingClient(transport: s), s)
    }

    func testCompleteSendsCodeAndDeviceName() async throws {
        let (c, stub) = client(200, #"{"device_id":"d1","name":"x","token":"bdv_abc"}"#)
        let d = try await c.complete(baseURL: base, code: "ABCD", deviceName: "My iPhone")
        XCTAssertEqual(d.token, "bdv_abc")
        XCTAssertFalse("\(d)".contains("bdv_abc"))
        XCTAssertEqual(stub.requests[0].url.absoluteString, "https://agent.example.com/pair/complete")
        XCTAssertEqual(String(decoding: stub.requests[0].body!, as: UTF8.self), #"{"code":"ABCD","device_name":"My iPhone"}"#)
        XCTAssertNil(stub.requests[0].headers["Authorization"])
    }

    func testStatusMapping() async {
        for (status, want) in [(401, PairingError.invalidCode), (429, .rateLimited), (409, .tooManyDevices), (530, .unavailable), (500, .server(status: 500))] {
            let (c, _) = client(status, "{}")
            do { _ = try await c.complete(baseURL: base, code: "x", deviceName: "d"); XCTFail() } catch { XCTAssertEqual(error as? PairingError, want) }
        }
        let (c, _) = client(200, #"{"token":"not-a-device-token"}"#)
        do { _ = try await c.complete(baseURL: base, code: "x", deviceName: "d"); XCTFail() } catch { XCTAssertEqual(error as? PairingError, .malformedResponse) }
    }

    func testHealthProbe() async {
        let up = HealthProbe(transport: StubTransport { _ in HTTPResponse(status: 200, body: Data()) })
        let down = HealthProbe(transport: StubTransport { _ in HTTPResponse(status: 530, body: Data()) })
        let upResult = await up.isUp(baseURL: base)
        let downResult = await down.isUp(baseURL: base)
        XCTAssertTrue(upResult)
        XCTAssertFalse(downResult)
    }
}

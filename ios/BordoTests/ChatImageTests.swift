import UIKit
import XCTest
@testable import Bordo

final class ImageAttachmentTests: XCTestCase {
    private func png(width: Int, height: Int, opaque: Bool = true) -> Data {
        let f = UIGraphicsImageRendererFormat()
        f.scale = 1
        f.opaque = opaque
        return UIGraphicsImageRenderer(size: CGSize(width: width, height: height), format: f).pngData { ctx in
            UIColor.systemRed.setFill()
            ctx.fill(CGRect(x: 0, y: 0, width: width / 2, height: height))
            UIColor.systemBlue.setFill()
            ctx.fill(CGRect(x: width / 2, y: 0, width: width - width / 2, height: height))
        }
    }

    func testALargePhotoIsShrunkToTheLongEdgeAndEncodedAsJPEG() throws {
        let up = try XCTUnwrap(ImageAttachments.prepare(png(width: 4000, height: 3000)))
        XCTAssertEqual(up.mediaType, "image/jpeg")
        XCTAssertEqual(Array(up.data.prefix(3)), [0xFF, 0xD8, 0xFF], "JPEG magic bytes, which the agent checks")
        let size = try XCTUnwrap(ImageAttachments.pixelSize(of: up.data))
        XCTAssertEqual(max(size.width, size.height), ImageAttachments.maxEdge)
        XCTAssertEqual(Double(size.width) / Double(size.height), 4.0 / 3.0, accuracy: 0.02, "aspect ratio is kept")
        XCTAssertLessThanOrEqual(up.data.count, ImageAttachments.maxBytes)
    }

    func testASmallPictureIsNotScaledUp() throws {
        let up = try XCTUnwrap(ImageAttachments.prepare(png(width: 300, height: 200)))
        let size = try XCTUnwrap(ImageAttachments.pixelSize(of: up.data))
        XCTAssertEqual(size.width, 300)
        XCTAssertEqual(size.height, 200)
    }

    func testATransparentPictureStillEncodes() throws {
        XCTAssertNotNil(ImageAttachments.prepare(png(width: 200, height: 200, opaque: false)))
    }

    func testDataThatIsNotAnImageIsRefused() {
        XCTAssertNil(ImageAttachments.prepare(Data("not an image".utf8)))
        XCTAssertNil(ImageAttachments.prepare(Data()))
    }

    func testTheWireFormIsMediaTypeAndBase64() {
        let up = ImageUpload(id: "x", data: Data([1, 2, 3]))
        XCTAssertEqual(up.json["media_type"].str, "image/jpeg")
        XCTAssertEqual(up.json["data"].str, "AQID")
    }
}

@MainActor
final class ChatImageMessageTests: XCTestCase {
    private func vm() -> ChatViewModel { ChatViewModel(client: AgentClient(port: 1, token: "")) }
    private func frame(_ s: String) -> ChatFrame {
        let j = JSON.parse(s)!
        return ChatFrame(kind: ChatFrame.Kind(rawValue: j["type"].str)!, json: j)
    }

    func testHistoryKeepsThePicturesOfAUserMessageEvenWithoutText() {
        let m = vm()
        m.handle(frame(#"{"type":"history","messages":[{"role":"user","content":"what is this?","images":[{"name":"0123456789abcdef.png","media_type":"image/png"}]},{"role":"assistant","content":"a button"},{"role":"user","content":"","images":[{"name":"fedcba9876543210.jpg","media_type":"image/jpeg"}]}]}"#))
        XCTAssertEqual(m.messages.count, 3, "a picture-only message is not dropped as empty")
        XCTAssertEqual(m.messages[0].images, [MessageImage(id: "0123456789abcdef.png", mediaType: "image/png", data: nil, name: "0123456789abcdef.png")])
        XCTAssertTrue(m.messages[1].images.isEmpty)
        XCTAssertEqual(m.messages[2].images.first?.mediaType, "image/jpeg")
    }

    func testHistoryWithoutPicturesIsUnchanged() {
        let m = vm()
        m.handle(frame(#"{"type":"history","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}"#))
        XCTAssertEqual(m.messages.map(\.content), ["hi", "hello"])
        XCTAssertTrue(m.messages.allSatisfy { $0.images.isEmpty })
    }

    func testARefusalForAnUnknownMessageStillShowsTheReason() {
        let m = vm()
        m.handle(frame(#"{"type":"error","client_id":"nope","content":"The model this server uses can't look at pictures."}"#))
        XCTAssertEqual(m.messages.count, 1)
        XCTAssertTrue(m.messages[0].isError)
        XCTAssertTrue(m.messages[0].content.contains("can't look at pictures"))
        XCTAssertFalse(m.busy)
    }
}

final class OutboxImageTests: XCTestCase {
    func testAnEntryKeepsItsPicturesForResending() {
        var o = Outbox()
        let up = ImageUpload(id: "a", data: Data([9]))
        let e = o.add("look", images: [up], id: "m1")
        XCTAssertEqual(o.entries.first?.images, [up])
        XCTAssertEqual(e.images.count, 1)
    }

    func testARefusedMessageIsNotSentAgain() {
        var o = Outbox()
        _ = o.add("look", images: [ImageUpload(data: Data([1]))], id: "m1")
        XCTAssertTrue(o.reject("m1"))
        XCTAssertTrue(o.isEmpty)
        XCTAssertFalse(o.reject("m1"))
    }

    func testAPictureOnlyMessageThatArrivedIsRecognisedAfterReconnect() {
        var o = Outbox()
        _ = o.add("", images: [ImageUpload(data: Data([1]))], id: "m1")
        XCTAssertEqual(o.reconcile(withLastUserText: ""), ["m1"])
    }
}

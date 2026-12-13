import XCTest
import SwiftUI
@testable import Bordo

final class GenUITests: XCTestCase {
    private let full = """
    {"v":1,"title":"Regions","components":[
      {"type":"status","label":"eu-central","state":"ok","detail":"2 pods"},
      {"type":"table","columns":["Region","Pods"],"rows":[["eu","2"],["us","0"]]},
      {"type":"chart","kind":"line","labels":["a","b"],"values":[1,2.5],"unit":"ms","title":"Latency"},
      {"type":"key_value","items":[{"label":"Image","value":"x:1"}]},
      {"type":"progress","value":0.4,"label":"Rollout"},
      {"type":"list","items":[{"title":"shop-api","subtitle":"go-http","state":"warn"}]},
      {"type":"buttons","buttons":[{"label":"Check","send":"Why is us empty?"}]},
      {"type":"link","label":"Docs","url":"https://example.com/a"},
      {"type":"text","text":"Note","style":"caption"}]}
    """

    func testParsesEveryComponent() throws {
        let spec = try XCTUnwrap(GenUISpec.parse(full))
        XCTAssertEqual(spec.title, "Regions")
        XCTAssertEqual(spec.components.count, 9)
        guard case .status(let label, let state, _) = spec.components[0] else { return XCTFail() }
        XCTAssertEqual(label, "eu-central"); XCTAssertEqual(state, .ok)
        guard case .table(let cols, let rows) = spec.components[1] else { return XCTFail() }
        XCTAssertEqual(cols, ["Region", "Pods"]); XCTAssertEqual(rows.count, 2)
        guard case .chart(let kind, _, let values, _, let unit) = spec.components[2] else { return XCTFail() }
        XCTAssertEqual(kind, "line"); XCTAssertEqual(values, [1, 2.5]); XCTAssertEqual(unit, "ms")
        guard case .buttons(let b) = spec.components[6] else { return XCTFail() }
        XCTAssertEqual(b.first?.send, "Why is us empty?")
    }

    func testUnknownComponentIsKeptAsUnsupported() throws {
        let spec = try XCTUnwrap(GenUISpec.parse(#"{"v":1,"components":[{"type":"carousel"},{"type":"text","text":"hi"}]}"#))
        XCTAssertEqual(spec.components.count, 2)
        guard case .unsupported(let t) = spec.components[0] else { return XCTFail() }
        XCTAssertEqual(t, "carousel")
    }

    func testOnlyHttpsLinksSurvive() throws {
        for bad in ["http://example.com", "javascript:alert(1)", "file:///etc/passwd", "bordo://x", ""] {
            let spec = try XCTUnwrap(GenUISpec.parse(#"{"v":1,"components":[{"type":"link","label":"x","url":"\#(bad)"}]}"#))
            guard case .unsupported = spec.components[0] else { return XCTFail("\(bad) must not become a link") }
        }
    }

    func testButtonsWithoutTextAreDropped() throws {
        let spec = try XCTUnwrap(GenUISpec.parse(#"{"v":1,"components":[{"type":"buttons","buttons":[{"label":"A"},{"label":"B","send":"go"}]}]}"#))
        guard case .buttons(let b) = spec.components[0] else { return XCTFail() }
        XCTAssertEqual(b.map(\.label), ["B"])
    }

    func testBadInputFallsBackToNil() {
        XCTAssertNil(GenUISpec.parse("not json"))
        XCTAssertNil(GenUISpec.parse("[]"))
        XCTAssertNil(GenUISpec.parse(#"{"v":1,"components":[]}"#))
        XCTAssertNil(GenUISpec.parse(#"{"v":9,"components":[{"type":"text","text":"x"}]}"#), "a newer spec version than this app understands")
        XCTAssertNil(GenUISpec.parse("{\"v\":1,\"components\":[{\"type\":\"text\",\"te"), "a block cut short")
    }

    func testProgressIsClamped() throws {
        let spec = try XCTUnwrap(GenUISpec.parse(#"{"v":1,"components":[{"type":"progress","value":7,"label":"x"}]}"#))
        guard case .progress(let v, _, _) = spec.components[0] else { return XCTFail() }
        XCTAssertEqual(v, 1)
    }

    func testReplyWithABlockParsesIntoACodeBlockWithTheFence() {
        let reply = "Here you go.\n\n```bordo-ui\n{\"v\":1,\"components\":[{\"type\":\"text\",\"text\":\"hi\"}]}\n```\n\nAnything else?"
        let blocks = MDParser.parse(reply)
        let langs = blocks.compactMap { b -> String? in if case .code(let l, _) = b { return l }; return nil }
        XCTAssertEqual(langs, [GenUISpec.fence])
    }

    @MainActor func testShowUIToolFramesAreNotShownAsToolCards() {
        let vm = ChatViewModel(client: AgentClient(port: 1, token: ""))
        vm.handle(ChatFrame(kind: .tool_call, json: ["type": "tool_call", "tool_name": "show_ui"]))
        vm.handle(ChatFrame(kind: .tool_result, json: ["type": "tool_result", "tool_name": "show_ui", "error": "bad"]))
        XCTAssertTrue(vm.messages.isEmpty)
        vm.handle(ChatFrame(kind: .tool_call, json: ["type": "tool_call", "tool_name": "project_list"]))
        XCTAssertEqual(vm.messages.count, 1)
    }

    /// Writes a picture of a sample card to $BORDO_SNAPSHOT_PATH for eyeballing; no-op otherwise.
    @MainActor func testRenderSampleCard() throws {
        guard let path = ProcessInfo.processInfo.environment["BORDO_SNAPSHOT_PATH"] else { throw XCTSkip("no BORDO_SNAPSHOT_PATH") }
        let view = GenUICard(source: full).environment(\.genUISend) { _ in }
            .padding(16).frame(width: 390).background(Color(.systemBackground))
        let r = ImageRenderer(content: view)
        r.scale = 2
        try XCTUnwrap(r.uiImage?.pngData()).write(to: URL(fileURLWithPath: path))
    }
}

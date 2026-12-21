import XCTest
@testable import Bordo

final class SlashCommandsTests: XCTestCase {
    private let all = [
        SlashCommand(name: "compact", description: "Summarise the conversation", hint: "[what to keep]"),
        SlashCommand(name: "code-review", description: "Review the diff"),
        SlashCommand(name: "recompact", description: "contains the typed text"),
    ]
    private func names(_ draft: String) -> [String] { SlashCommands.matching(draft, in: all).map(\.name) }

    func testAloneSlashListsEverything() {
        XCTAssertEqual(names("/"), ["compact", "code-review", "recompact"])
    }

    func testPrefixMatchesComeBeforeContainsMatches() {
        XCTAssertEqual(names("/co"), ["compact", "code-review", "recompact"])
        XCTAssertEqual(names("/compa"), ["compact", "recompact"])
        XCTAssertEqual(names("/COD"), ["code-review"], "matching ignores case")
    }

    func testNoMenuOnceThereIsAnArgumentOrNoSlash() {
        XCTAssertTrue(names("/compact keep the deploy").isEmpty)
        XCTAssertTrue(names("/compact ").isEmpty)
        XCTAssertTrue(names("compact").isEmpty)
        XCTAssertTrue(names("see /etc/hosts").isEmpty)
        XCTAssertTrue(names("").isEmpty)
    }

    func testNothingMatches() {
        XCTAssertTrue(names("/zzz").isEmpty)
    }

    func testPickingInsertsTheNameAndASpace() {
        XCTAssertEqual(all[0].insertion, "/compact ")
        XCTAssertTrue(names(all[0].insertion).isEmpty, "the menu closes after a pick")
    }

    func testParsesTheAgentsList() {
        let c = SlashCommand(json: .object(["name": .string("compact"), "description": .string("d"), "hint": .string("[x]")]))
        XCTAssertEqual(c, SlashCommand(name: "compact", description: "d", hint: "[x]"))
    }
}

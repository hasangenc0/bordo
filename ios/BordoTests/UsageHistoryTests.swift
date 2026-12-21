import XCTest
@testable import Bordo

final class UsageHistoryTests: XCTestCase {
    private func day(_ d: String, _ input: Int, _ output: Int, turns: Int = 1) -> JSON {
        .object(["date": .string(d), "input_tokens": .number(Double(input)), "output_tokens": .number(Double(output)), "turns": .number(Double(turns))])
    }

    func testParsesTheAgentsUsageReport() {
        let json = JSON.object([
            "period_days": .number(7),
            "total": .object(["input_tokens": .number(1000), "cache_read_tokens": .number(3000), "output_tokens": .number(200), "turns": .number(4), "tool_calls": .number(12), "model_calls": .number(9)]),
            "days": .array([day("2026-12-17", 600, 100), day("2026-12-18", 400, 100)]),
            "chats": .array([.object(["id": .string("c1"), "title": .string(""), "input_tokens": .number(900), "output_tokens": .number(50), "turns": .number(2)])]),
        ])
        let u = UsageHistory(json: json)
        XCTAssertEqual(u.periodDays, 7)
        XCTAssertEqual(u.total.totalInput, 4000)
        XCTAssertEqual(u.total.total, 4200)
        XCTAssertEqual(u.total.cachedShare, 0.75, accuracy: 0.001)
        XCTAssertEqual(u.days.count, 2)
        XCTAssertEqual(u.chats.first?.title, "Untitled chat")
    }

    func testFilledGivesOneBarPerDayWithGapsAsZero() {
        var u = UsageHistory(json: .object(["period_days": .number(3), "days": .array([day("2026-12-16", 10, 5)])]))
        u.periodDays = 3
        let now = ISO8601DateFormatter().date(from: "2026-12-18T10:00:00Z")!
        let filled = u.filled(now: now)
        XCTAssertEqual(filled.count, 3)
        XCTAssertEqual(filled.map(\.totals.total), [15, 0, 0])
    }

    func testAnEmptyReportIsFine() {
        let u = UsageHistory(json: .object([:]))
        XCTAssertEqual(u.total.turns, 0)
        XCTAssertEqual(u.total.cachedShare, 0)
        XCTAssertEqual(u.filled().count, 30)
    }

    func testLiveLineShowsWhatItIsDoingHowLongAndHowMuch() {
        let start = Date(timeIntervalSince1970: 1000)
        let usage = TurnUsage(json: .object(["output_tokens": .number(33_100), "input_tokens": .number(900_000)]))
        XCTAssertEqual(ThinkingIndicator.line(status: "Reading Dockerfile", started: start, usage: usage, now: start.addingTimeInterval(322)),
                       "Reading Dockerfile · 5m 22s · ↓ 33k tokens")
        XCTAssertEqual(ThinkingIndicator.line(status: nil, started: start, usage: nil, now: start.addingTimeInterval(1)), "Thinking…",
                       "no clock in the first seconds, and nothing to count before the first model call")
        XCTAssertEqual(ThinkingIndicator.line(status: nil, started: start, usage: nil, now: start.addingTimeInterval(45)), "Thinking… · 45s")
    }
}

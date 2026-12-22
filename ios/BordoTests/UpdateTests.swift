import XCTest
@testable import Bordo

private let instant: Sleeper = { _ in }

/// A scripted update API: each status call pops the next answer (the last one repeats).
private final class ScriptedUpdateAPI: UpdateAPI, @unchecked Sendable {
    enum Step { case status(UpdateStatus), fail }
    struct Down: Error {}
    private let lock = NSLock()
    var script: [Step]
    var applyError: Error?
    private(set) var applied: [String?] = []
    private(set) var rollbacks = 0
    private(set) var statusCalls = 0

    init(_ script: [Step]) { self.script = script }

    func updateStatus() async throws -> UpdateStatus {
        lock.lock(); defer { lock.unlock() }
        statusCalls += 1
        let step = script.count > 1 ? script.removeFirst() : script[0]
        switch step { case .status(let s): return s; case .fail: throw Down() }
    }
    func updateApply(version: String?) async throws {
        applied.append(version)
        if let applyError { throw applyError }
    }
    func updateRollback() async throws { rollbacks += 1 }
}

// Shapes mirror supervisor.UpdateState / handleUpdateStatus and the agent's /ops/update/status wrapper.
private func statusJSON(phase: String = "idle", kind: String = "", available: Bool = true, rollback: Bool = false,
                        steps: [(String, String, String)] = [], message: String = "", target: String = "") -> UpdateStatus {
    var update: [String: JSON] = [
        "phase": .string(phase),
        "steps": .array(steps.map { ["service": .string($0.0), "status": .string($0.1), "error": .string($0.2)] }),
    ]
    if !kind.isEmpty { update["kind"] = .string(kind) }
    if !message.isEmpty { update["message"] = .string(message) }
    if !target.isEmpty { update["target_version"] = .string(target) }
    return UpdateStatus(json: [
        "supervisor": true,
        "supervisor_version": "v0.5.3",
        "latest_version": "v0.6.0",
        "current_version": "v0.5.3",
        "supervisor_ok": true,
        "update_available": .bool(available),
        "can_rollback": .bool(rollback),
        "services": [
            ["name": "bordod", "state": "running", "up_to_date": false],
            ["name": "bordo-agent", "state": "running", "up_to_date": false],
            ["name": "bordo-sandbox", "state": "absent", "up_to_date": false],
        ],
        "update": .object(update),
    ])
}

final class UpdateParsingTests: XCTestCase {
    func testDecodesTheAgentsStatusAnswer() {
        let json = JSON.parse(#"""
        {"supervisor":true,"supervisor_version":"v0.5.3","latest_version":"v0.6.0","current_version":"v0.5.3",
         "supervisor_ok":true,"update_available":true,"can_rollback":true,
         "services":[{"name":"bordod","state":"running","running_image":"x","target_image":"y","up_to_date":false},
                     {"name":"bordo-sandbox","state":"absent","up_to_date":false}],
         "update":{"phase":"updating","kind":"update","target_version":"v0.6.0","started_at":"2026-01-01T00:00:00Z","message":"",
                   "steps":[{"service":"bordod","status":"done"},{"service":"bordo-agent","status":"failed","error":"did not start"}]}}
        """#)!
        let s = UpdateStatus(json: json)
        XCTAssertTrue(s.supervisor)
        XCTAssertEqual(s.currentVersion, "v0.5.3"); XCTAssertEqual(s.latestVersion, "v0.6.0")
        XCTAssertTrue(s.updateAvailable); XCTAssertTrue(s.canRollback)
        XCTAssertEqual(s.services.map(\.name), ["bordod"], "absent services are not shown")
        XCTAssertEqual(s.services.first?.friendlyName, "Control plane")
        XCTAssertEqual(s.progress.phase, .updating)
        XCTAssertEqual(s.progress.steps.map(\.status), ["done", "failed"])
        XCTAssertEqual(s.progress.steps[1].error, "did not start")
        XCTAssertFalse(s.canApply, "an update is already running")
    }

    func testSupervisorOffAnswer() {
        // handleUpdateStatus without a supervisor
        let s = UpdateStatus(json: JSON.parse(#"{"supervisor":false,"update_available":false,"error":"the supervisor is not set up"}"#)!)
        XCTAssertFalse(s.supervisor); XCTAssertFalse(s.canApply)
        XCTAssertEqual(s.progress.phase, .idle)
        XCTAssertEqual(s.services, [])
    }

    func testManifestErrorAndOldHelper() {
        let s = UpdateStatus(json: JSON.parse(#"{"supervisor":true,"manifest_error":"could not reach the release server","update_available":false}"#)!)
        XCTAssertEqual(s.manifestError, "could not reach the release server")
        let old = UpdateStatus(json: JSON.parse(#"{"supervisor":true,"supervisor_ok":false,"supervisor_message":"needs v0.6.0","update_available":true}"#)!)
        XCTAssertFalse(old.helperNewEnough); XCTAssertFalse(old.canApply)
    }

    func testPhases() {
        for p in ["pulling", "updating", "verifying", "rolling_back"] { XCTAssertTrue(UpdatePhase(p).isRunning, p) }
        for p in ["succeeded", "rolled_back", "failed"] { XCTAssertTrue(UpdatePhase(p).isFinished, p) }
        XCTAssertEqual(UpdatePhase("brand-new"), .unknown("brand-new"))
        XCTAssertFalse(UpdatePhase("brand-new").isRunning)
    }
}

@MainActor
final class UpdatesModelTests: XCTestCase {
    func testApplyHappyPathSendsTheShownVersionAndReportsSuccess() async {
        let api = ScriptedUpdateAPI([
            .status(statusJSON()),                                                           // load
            .status(statusJSON(phase: "pulling", kind: "update", steps: [("bordod", "pending", "")])),
            .status(statusJSON(phase: "updating", kind: "update", steps: [("bordod", "updating", "")])),
            .status(statusJSON(phase: "succeeded", kind: "update", available: false, target: "v0.6.0")),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load()
        await m.apply()
        XCTAssertEqual(api.applied, ["v0.6.0"])
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
        XCTAssertFalse(m.working)
    }

    func testStaleFinishedStateRightAfterApplyIsNotTakenAsTheResult() async {
        // The status still shows the previous run's end for one poll, then the new run.
        let api = ScriptedUpdateAPI([
            .status(statusJSON(phase: "succeeded", kind: "update")),
            .status(statusJSON(phase: "failed", kind: "update", message: "old failure")),
            .status(statusJSON(phase: "pulling", kind: "update")),
            .status(statusJSON(phase: "succeeded", kind: "update", target: "v0.6.0")),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load()
        await m.apply()
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
    }

    func testConnectionLossWhileTheAgentRestartsIsTolerated() async {
        var restarts = 0
        let api = ScriptedUpdateAPI([
            .status(statusJSON()),
            .status(statusJSON(phase: "updating", kind: "update")),
            .fail, .fail, .fail,                                                              // the agent is being replaced
            .status(statusJSON(phase: "verifying", kind: "update")),
            .status(statusJSON(phase: "succeeded", kind: "update", target: "v0.6.0")),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1, afterAgentRestart: { restarts += 1 })
        await m.load()
        await m.apply()
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
        XCTAssertNil(m.error, "dropped polls during a restart are not errors")
        XCTAssertEqual(restarts, 1, "the app re-checks its connection once the agent is back")
        XCTAssertFalse(m.reconnecting)
    }

    func testEndedWhileTheAppWasOfflineStillReportsTheResult() async {
        let api = ScriptedUpdateAPI([
            .status(statusJSON()),
            .fail, .fail,
            .status(statusJSON(phase: "succeeded", kind: "update", target: "v0.6.0")),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load(); await m.apply()
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
    }

    func testRolledBackAndFailedOutcomes() async {
        let rb = ScriptedUpdateAPI([.status(statusJSON()), .status(statusJSON(phase: "verifying", kind: "update")),
                                    .status(statusJSON(phase: "rolled_back", kind: "update"))])
        let m1 = UpdatesModel(api: rb, sleep: instant, pollSeconds: 1)
        await m1.load(); await m1.apply()
        guard case .rolledBack(let text)? = m1.outcome else { return XCTFail("\(String(describing: m1.outcome))") }
        XCTAssertTrue(text.contains("went back"))

        let bad = ScriptedUpdateAPI([.status(statusJSON()), .status(statusJSON(phase: "pulling", kind: "update")),
                                     .status(statusJSON(phase: "failed", kind: "update", steps: [("bordod", "failed", "pull failed: no space left")]))])
        let m2 = UpdatesModel(api: bad, sleep: instant, pollSeconds: 1)
        await m2.load(); await m2.apply()
        XCTAssertEqual(m2.outcome, .failed("pull failed: no space left"))
    }

    func testRefusedApplyShowsTheServersReasonAndDoesNotPoll() async {
        let api = ScriptedUpdateAPI([.status(statusJSON())])
        api.applyError = AgentError(status: 409, message: "everything is already up to date")
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load()
        let before = api.statusCalls
        await m.apply()
        XCTAssertEqual(m.error, "everything is already up to date")
        XCTAssertEqual(api.statusCalls, before)
        XCTAssertNil(m.outcome)
    }

    func testAlreadyRunningIsWatchedNotShownAsAnError() async {
        let api = ScriptedUpdateAPI([.status(statusJSON()), .status(statusJSON(phase: "updating", kind: "update")),
                                     .status(statusJSON(phase: "succeeded", kind: "update", target: "v0.6.0"))])
        api.applyError = AgentError(status: 409, message: "an update is already running")
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load(); await m.apply()
        XCTAssertNil(m.error)
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
    }

    func testApplyIsIgnoredWhenNothingToUpdateOrNoSupervisor() async {
        let none = ScriptedUpdateAPI([.status(statusJSON(available: false))])
        let m1 = UpdatesModel(api: none, sleep: instant, pollSeconds: 1)
        await m1.load(); await m1.apply()
        XCTAssertTrue(none.applied.isEmpty)

        let off = ScriptedUpdateAPI([.status(UpdateStatus(json: ["supervisor": .bool(false), "error": "the supervisor is not set up"]))])
        let m2 = UpdatesModel(api: off, sleep: instant, pollSeconds: 1)
        await m2.load(); await m2.apply(); await m2.rollback()
        XCTAssertTrue(off.applied.isEmpty); XCTAssertEqual(off.rollbacks, 0)
    }

    func testRollbackWatchesToTheEnd() async {
        let api = ScriptedUpdateAPI([
            .status(statusJSON(available: false, rollback: true)),
            .status(statusJSON(phase: "rolling_back", kind: "rollback", available: false, rollback: true)),
            .status(statusJSON(phase: "succeeded", kind: "rollback", available: true)),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load(); await m.rollback()
        XCTAssertEqual(api.rollbacks, 1)
        XCTAssertEqual(m.outcome, .succeeded("Went back to the previous version."))
    }

    func testOlderAgentWithoutTheRouteReadsAsNotSetUp() async {
        final class Old: UpdateAPI, @unchecked Sendable {
            func updateStatus() async throws -> UpdateStatus { throw AgentError(status: 404, message: "Request failed (404)") }
            func updateApply(version: String?) async throws {}
            func updateRollback() async throws {}
        }
        let m = UpdatesModel(api: Old(), sleep: instant, pollSeconds: 1)
        await m.load()
        XCTAssertEqual(m.status?.supervisor, false)
        XCTAssertNil(m.error)
    }

    func testOpeningTheScreenMidUpdateKeepsWatching() async {
        let api = ScriptedUpdateAPI([
            .status(statusJSON(phase: "updating", kind: "update")),
            .status(statusJSON(phase: "succeeded", kind: "update", target: "v0.6.0")),
        ])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 1)
        await m.load()
        XCTAssertEqual(m.outcome, .succeeded("Bordo is updated to v0.6.0."))
    }

    func testGivesUpWatchingAfterTheLimit() async {
        let api = ScriptedUpdateAPI([.status(statusJSON()), .status(statusJSON(phase: "pulling", kind: "update"))])
        let m = UpdatesModel(api: api, sleep: instant, pollSeconds: 10, maxWaitSeconds: 30)
        await m.load(); await m.apply()
        XCTAssertEqual(m.outcome, .stillRunning)
        XCTAssertFalse(m.working)
    }
}

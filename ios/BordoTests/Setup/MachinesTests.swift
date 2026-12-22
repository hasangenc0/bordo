import XCTest
@testable import Bordo

/// The "let Bordo add machines" choice (Hetzner token in boot.json) and removal of the machines
/// the agent added.
@MainActor
final class MachinesTests: XCTestCase {
    private let parent = ServerSetupCoordinator.serverName(for: "agent.example.com")

    private func boot(_ cloud: FakeCloud, _ index: Int = 0) -> String {
        let userData = cloud.createdServerBodies[index]["user_data"] as! String
        let b64 = userData.components(separatedBy: "content: ")[1].components(separatedBy: "\n")[0]
        return String(decoding: Data(base64Encoded: b64)!, as: UTF8.self)
    }

    private func setUpServer(_ h: SetupHarness, allow: Bool = true) async -> UUID {
        let c = h.coordinator()
        c.setAllowMachines(allow)
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        return h.states.all()[0].profileID!
    }

    // MARK: Setup

    func testTokenIsInBootJSONByDefault() async {
        let h = SetupHarness()
        let c = h.coordinator()
        XCTAssertTrue(c.allowMachines)
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        XCTAssertTrue(boot(h.cloud).contains(#""hcloud_token":"HZ-TOKEN-123""#))
        XCTAssertTrue(h.states.all()[0].allowMachines)
        XCTAssertFalse(h.states.all().map { "\($0)" }.joined().contains("HZ-TOKEN"))
    }

    func testTokenIsOmittedWhenTurnedOff() async {
        let h = SetupHarness()
        _ = await setUpServer(h, allow: false)
        XCTAssertFalse(boot(h.cloud).contains("hcloud_token"))
        XCTAssertFalse(boot(h.cloud).contains("HZ-TOKEN"))
        XCTAssertFalse(h.states.all()[0].allowMachines)
    }

    func testResumedSetupBuildsTheSameUserData() async throws {
        for allow in [true, false] {
            let h = SetupHarness()
            h.cloud.neverHealthy = true
            let c1 = h.coordinator()
            c1.setAllowMachines(allow)
            _ = await h.walkToLLM(c1)
            await c1.submitLLM(provider: .deepseek, key: "k")
            // the app was killed and the server vanished: a new coordinator re-creates it
            h.cloud.removeServerBehindBack()
            let c2 = h.coordinator()
            XCTAssertEqual(c2.allowMachines, allow, "restored from the saved state")
            await c2.retry()
            XCTAssertEqual(h.cloud.createdServerBodies.count, 2)
            XCTAssertEqual(boot(h.cloud, 0), boot(h.cloud, 1))
            XCTAssertEqual(boot(h.cloud, 1).contains("hcloud_token"), allow)
        }
    }

    func testOldSavedStateWithoutTheFieldDecodesAsOn() throws {
        var s = SetupState(hostname: "agent.example.com", subdomain: "agent", zoneID: "z", zoneName: "example.com",
                           accountID: "a", serverName: parent, llmProvider: "deepseek")
        s.serverID = 7
        let enc = JSONEncoder()
        var obj = try JSONSerialization.jsonObject(with: enc.encode(s)) as! [String: Any]
        XCTAssertNotNil(obj["allowMachines"])
        obj.removeValue(forKey: "allowMachines")
        let old = try JSONSerialization.data(withJSONObject: obj)
        let back = try JSONDecoder().decode(SetupState.self, from: old)
        XCTAssertTrue(back.allowMachines)
        XCTAssertEqual(back.serverID, 7)
        s.allowMachines = false
        XCTAssertFalse(try JSONDecoder().decode(SetupState.self, from: enc.encode(s)).allowMachines)
    }

    func testFileStoreKeepsTheChoice() throws {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("bordo-state-\(UUID().uuidString).json")
        defer { try? FileManager.default.removeItem(at: url) }
        var s = SetupState(hostname: "a.example.com", subdomain: "a", zoneID: "z", zoneName: "example.com",
                           accountID: "a", serverName: "bordo-a-example-com", llmProvider: "deepseek")
        s.allowMachines = false
        FileSetupStateStore(url: url).save(s)
        XCTAssertEqual(FileSetupStateStore(url: url).all().first?.allowMachines, false)
    }

    func testScrubberRemovesTheHetznerToken() {
        let m = SetupFailureMapper(scrubber: SecretScrubber(secrets: ["HZ-TOKEN-123"]))
        let (f, _) = m.map(CloudflareAPIError.api(status: 400, messages: ["bad HZ-TOKEN-123"]))
        XCTAssertFalse(f.message.contains("HZ-TOKEN-123"))
    }

    // MARK: Removal

    func testRemovalDeletesLabelledMachinesAndOnlyThose() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        let mine1 = h.cloud.addMachine(parent: parent)
        let mine2 = h.cloud.addMachine(parent: parent, extra: ["bordo-region": "fsn1"])
        let otherParent = h.cloud.addMachine(parent: "bordo-other-example-com")
        let noParent = h.cloud.addMachine(parent: nil)
        let notBordo = h.cloud.addMachine(parent: parent, managedBy: "terraform")
        let noLabels = h.cloud.addMachine(parent: nil, managedBy: nil)

        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        XCTAssertEqual(r.step, .done)
        for m in [mine1, mine2] { XCTAssertFalse(h.cloud.hasServer(m.server)); XCTAssertFalse(h.cloud.hasFirewall(m.firewall)) }
        for m in [otherParent, noParent, notBordo, noLabels] {
            XCTAssertTrue(h.cloud.hasServer(m.server)); XCTAssertTrue(h.cloud.hasFirewall(m.firewall))
        }
        XCTAssertTrue(h.cloud.selectorQueries.allSatisfy { $0 == "managed-by=bordo-app,bordo-parent=\(parent)" })
        XCTAssertEqual(h.profiles.deleted, [pid])
        XCTAssertTrue(h.states.all().isEmpty)
    }

    func testServersAreDeletedAndGoneBeforeFirewalls() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        h.cloud.serverLingerLists = 3
        h.cloud.firewallBusyCount = 0
        let m = h.cloud.addMachine(parent: parent)
        let before = h.cloud.allRequestLog.count
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        XCTAssertEqual(r.step, .done)
        XCTAssertFalse(h.cloud.hasFirewall(m.firewall))
        let log = Array(h.cloud.allRequestLog[before...])
        let childServerDelete = log.firstIndex { $0 == "DELETE api.hetzner.cloud/v1/servers/\(m.server)" }!
        let childFirewallDelete = log.firstIndex { $0 == "DELETE api.hetzner.cloud/v1/firewalls/\(m.firewall)" }!
        let polls = log[childServerDelete..<childFirewallDelete].filter { $0 == "GET api.hetzner.cloud/v1/servers" }.count
        XCTAssertGreaterThanOrEqual(polls, 3, "waited for the lingering server to disappear")
        let parentDelete = log.firstIndex { $0.hasPrefix("DELETE api.hetzner.cloud/v1/servers/") && !$0.hasSuffix("/\(m.server)") }!
        XCTAssertGreaterThan(parentDelete, childFirewallDelete, "children are removed before the parent server")
    }

    func testResumesAfterAFailureMidWay() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        let m = h.cloud.addMachine(parent: parent)
        h.cloud.firewallBusyCount = 1000   // Hetzner keeps saying the firewall is attached
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        guard case .failed(let f) = r.step else { return XCTFail("\(r.step)") }
        XCTAssertTrue(f.canRetry)
        XCTAssertFalse(h.cloud.hasServer(m.server), "the machine itself was already deleted")
        XCTAssertTrue(h.cloud.hasFirewall(m.firewall))
        XCTAssertEqual(h.states.all().count, 1, "setup record kept so the removal can be retried")
        XCTAssertTrue(h.profiles.deleted.isEmpty)
        let shown = [f.title, f.message, "\(f)"].joined()
        XCTAssertFalse(shown.contains("HZ-TOKEN-123"))

        // a second run (a new process) finishes the job
        h.cloud.firewallBusyCount = 0
        let r2 = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r2.remove()
        XCTAssertEqual(r2.step, .done)
        XCTAssertFalse(h.cloud.hasFirewall(m.firewall))
        XCTAssertEqual(h.cloud.servers.count + h.cloud.firewalls.count + h.cloud.tunnels.count, 0)
    }

    func testRemovalIsIdempotentWithNoMachines() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        XCTAssertEqual(r.step, .done)
        XCTAssertEqual(h.cloud.servers.count + h.cloud.firewalls.count, 0)
    }

    func testMachineThatVanishesBetweenListAndDeleteIsFine() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        let m = h.cloud.addMachine(parent: parent)
        h.cloud.notFoundOnce = ["DELETE api.hetzner.cloud/v1/servers/\(m.server)"]
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        XCTAssertEqual(r.step, .done)
        XCTAssertFalse(h.cloud.hasFirewall(m.firewall))
    }

    func testCancelAlsoRemovesLabelledMachines() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        h.cloud.firewallBusyCount = 0
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        let mine = h.cloud.addMachine(parent: parent)
        let other = h.cloud.addMachine(parent: "bordo-other-example-com")
        await c.cancel()
        XCTAssertEqual(c.step, .welcome)
        XCTAssertFalse(h.cloud.hasServer(mine.server))
        XCTAssertFalse(h.cloud.hasFirewall(mine.firewall))
        XCTAssertTrue(h.cloud.hasServer(other.server))
    }

    func testChildMatcherNeedsBothLabels() {
        XCTAssertTrue(HetznerClient.isChild(["managed-by": "bordo-app", "bordo-parent": "p"], of: "p"))
        XCTAssertFalse(HetznerClient.isChild(["bordo-parent": "p"], of: "p"))
        XCTAssertFalse(HetznerClient.isChild(["managed-by": "bordo-app"], of: "p"))
        XCTAssertFalse(HetznerClient.isChild(["managed-by": "bordo-app", "bordo-parent": "q"], of: "p"))
    }
}

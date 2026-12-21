import XCTest
@testable import Bordo

final class Counter: @unchecked Sendable {
    private let l = NSLock(); private var n = 0
    func next() -> Int { l.lock(); defer { l.unlock() }; n += 1; return n }
}

@MainActor
final class SetupHarness {
    let cloud = FakeCloud()
    let presenter = FakeAuthPresenter()
    let profiles = FakeProfileSink()
    let cfTokens = InMemoryCloudflareTokenStore()
    let secrets = InMemorySetupSecretStore()
    let states = InMemorySetupStateStore()
    let script = Data("#!/bin/sh\nexit 0\n".utf8)
    var sleeps: [TimeInterval] = []

    func env() -> SetupEnvironment {
        let cloud = self.cloud
        var e = SetupEnvironment(oauth: CloudflareOAuth(transport: cloud, now: { cloud.now }),
                                 presenter: presenter, profiles: profiles, deviceName: "Test iPhone")
        e.transport = cloud
        e.cloudflareTokens = cfTokens
        e.secrets = secrets
        e.states = states
        e.script = { [script] in script }
        e.cliVersion = "v9.9.9"
        e.now = { cloud.now }
        e.sleep = { cloud.advance($0) }
        e.random = { n in (0..<n).map { UInt8($0 % 31) } }
        return e
    }

    func coordinator() -> ServerSetupCoordinator { ServerSetupCoordinator(environment: env()) }

    /// welcome -> ... -> llmKey, ready to provision.
    func walkToLLM(_ c: ServerSetupCoordinator, sub: String = "agent") async -> SetupZone? {
        c.start()
        await c.signInWithCloudflare()
        guard case .chooseDomain(let zones) = c.step else { return nil }
        c.chooseDomain(zones[0], subdomain: sub)
        await c.submitHetznerToken("  HZ-TOKEN-123  ")
        return zones[0]
    }
}

@MainActor
final class ServerSetupFlowTests: XCTestCase {
    func testHappyPath() async throws {
        let h = SetupHarness()
        let c = h.coordinator()
        XCTAssertEqual(c.step, .welcome)
        c.start()
        XCTAssertEqual(c.step, .cloudflareSignIn)
        await c.signInWithCloudflare()
        guard case .chooseDomain(let zones) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(zones, [SetupZone(id: "zone1", name: "example.com", accountID: "acct1")])
        XCTAssertNil(c.notice)

        c.chooseDomain(zones[0], subdomain: "Agent")
        XCTAssertEqual(c.hostnamePreview, "agent.example.com")
        XCTAssertEqual(c.step, .hetznerToken)

        await c.submitHetznerToken("  HZ-TOKEN-123  ")
        XCTAssertEqual(c.step, .llmKey)
        XCTAssertEqual(h.secrets.get(.hetznerToken, scope: nil), "HZ-TOKEN-123")

        await c.submitLLM(provider: .anthropic, key: " sk-ant-KEY ")
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))

        // tunnel + DNS, agent token, firewall (no inbound rules), one server
        XCTAssertEqual(h.cloud.tunnels.count, 1)
        XCTAssertEqual(h.cloud.dns.count, 1)
        XCTAssertEqual(h.cloud.userTokens.count, 1)
        let policies = h.cloud.mintBodies[0]["policies"] as! [[String: Any]]
        XCTAssertEqual(policies.count, 2)
        let ids = policies.flatMap { ($0["permission_groups"] as! [[String: String]]).map { $0["id"]! } }
        XCTAssertEqual(Set(ids), ["4755a26eedb94da69e1066d98aa820be", "c8fed203ed3043cba015a93ad1616f1f",
                                  "c07321b023e944ff818fec44d8203567", "c1fde68c7bcc44588cbb6ddbc16d6480"])
        XCTAssertEqual(Set(policies.flatMap { ($0["resources"] as! [String: String]).keys }),
                       ["com.cloudflare.api.account.zone.zone1", "com.cloudflare.api.account.acct1"])
        XCTAssertEqual((h.cloud.createdFirewallBodies[0]["rules"] as! [Any]).count, 0)
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1)
        let sb = h.cloud.createdServerBodies[0]
        XCTAssertEqual(sb["server_type"] as? String, "cx23")
        XCTAssertEqual(sb["image"] as? String, "ubuntu-24.04")
        XCTAssertEqual(sb["location"] as? String, "fsn1")
        XCTAssertEqual(sb["start_after_create"] as? Bool, true)
        let labels = sb["labels"] as! [String: String]
        XCTAssertEqual(labels["bordo-owner"], "app")
        XCTAssertEqual(labels["managed-by"], "bordo-app")
        XCTAssertEqual(labels["bordo-cf-host"], "agent.example.com")
        XCTAssertEqual(labels["bordo-cf-zone"], "zone1")
        XCTAssertEqual(labels["bordo-cf-account"], "acct1")
        XCTAssertTrue(labels["bordo-cf-tunnel"]!.hasPrefix("tun"))
        XCTAssertTrue(labels.values.allSatisfy { $0.count <= 63 })

        // user data carries the boot config in base64, with the pair hash and not the code
        let userData = sb["user_data"] as! String
        let bootB64 = userData.components(separatedBy: "content: ")[1].components(separatedBy: "\n")[0]
        let boot = String(decoding: Data(base64Encoded: bootB64)!, as: UTF8.self)
        let code = BootCode(code: String((0..<16).map { BootCode.alphabet[$0 % 31] }))
        XCTAssertTrue(boot.hasPrefix(#"{"version":1,"hostname":"agent.example.com","tunnel_token":"CONNECTOR-TOKEN-tun"#))
        XCTAssertTrue(boot.contains(#""pair_hash":"\#(code.pairHash)","llm_provider":"anthropic","llm_key":"sk-ant-KEY","cloudflare_api_token":"AGENT-API-TOKEN-"#))
        XCTAssertTrue(boot.hasSuffix(#""cli_version":"v9.9.9"}"#))
        XCTAssertFalse(userData.contains("sk-ant-KEY"))

        // pairing used the real field names and the code, then the profile was saved with the token
        XCTAssertEqual(h.cloud.pairBodies.count, 1)
        XCTAssertEqual(h.cloud.pairBodies[0]["code"] as? String, code.code)
        XCTAssertEqual(h.cloud.pairBodies[0]["device_name"] as? String, "Test iPhone")
        let (p, s) = try XCTUnwrap(h.profiles.saved.first)
        XCTAssertEqual(p.transport, .https)
        XCTAssertEqual(p.url, "https://agent.example.com")
        XCTAssertEqual(s.agentToken, "bdv_DEVICE-TOKEN")

        // throwaway secrets are gone; the Hetzner token stays for later removal
        let sid = h.states.all()[0].id.uuidString
        XCTAssertNil(h.secrets.get(.llmKey, scope: sid))
        XCTAssertNil(h.secrets.get(.pairCode, scope: sid))
        XCTAssertEqual(h.states.all()[0].stage, .complete)
        XCTAssertEqual(h.states.all()[0].profileID, p.id)
    }

    func testProgressLabelsFollowElapsedTime() async throws {
        XCTAssertEqual(ServerSetupCoordinator.bootLabel(elapsed: 5), "Starting the server")
        XCTAssertEqual(ServerSetupCoordinator.bootLabel(elapsed: 90), "Installing Docker")
        XCTAssertEqual(ServerSetupCoordinator.bootLabel(elapsed: 400), "Starting Bordo")
        XCTAssertEqual(ServerSetupCoordinator.bootLabel(elapsed: 700), "Still starting. The first start can take a while")
    }

    // MARK: Inputs

    func testInvalidSubdomainRejected() async {
        let h = SetupHarness()
        let c = h.coordinator()
        c.start(); await c.signInWithCloudflare()
        guard case .chooseDomain(let zones) = c.step else { return XCTFail() }
        for bad in ["", "-a", "a.b", "a b", "a_b", "ü"] {
            c.chooseDomain(zones[0], subdomain: bad)
            XCTAssertNotNil(c.inputError, bad)
            XCTAssertEqual(c.step, .chooseDomain(zones: zones))
        }
    }

    func testCloudflareSignInCancelledStaysOnSignIn() async {
        let h = SetupHarness()
        h.presenter.cancel = true
        let c = h.coordinator()
        c.start(); await c.signInWithCloudflare()
        XCTAssertEqual(c.step, .cloudflareSignIn)
        XCTAssertNotNil(c.notice)
    }

    func testHetznerInvalidToken() async {
        let h = SetupHarness()
        h.cloud.hetznerTokenValid = false
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        XCTAssertEqual(c.step, .hetznerToken)
        XCTAssertNotNil(c.inputError)
        XCTAssertNil(h.secrets.get(.hetznerToken, scope: nil))
        XCTAssertFalse(c.inputError!.contains("HZ-TOKEN"))
    }

    // MARK: Sensitive scope declined

    func testSensitiveScopeDeclinedContinuesWithoutAgentToken() async throws {
        let h = SetupHarness()
        h.cloud.oauthScope = "offline_access dns.write"
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        XCTAssertNotNil(c.notice, "UI is told, non-fatally")
        await c.submitLLM(provider: .deepseek, key: "ds-key")
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.mintBodies.count, 0)
        let ud = h.cloud.createdServerBodies[0]["user_data"] as! String
        let boot = String(decoding: Data(base64Encoded: ud.components(separatedBy: "content: ")[1].components(separatedBy: "\n")[0])!, as: UTF8.self)
        XCTAssertFalse(boot.contains("cloudflare_api_token"))
        XCTAssertTrue(boot.contains(#""llm_provider":"deepseek""#))
    }

    func testUnknownScopeButMintRefusedFallsBack() async throws {
        let h = SetupHarness()
        h.cloud.oauthScope = ""        // server did not report scopes; the mint itself gets a 403
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        // FakeCloud decides 403 from oauthScope, which is empty here
        await c.submitLLM(provider: .deepseek, key: "k")
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertNotNil(c.notice)
    }

    // MARK: Location fallback

    func testLocationFallback() async throws {
        let h = SetupHarness()
        h.cloud.unavailableLocations = ["fsn1", "nbg1"]
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1)
        XCTAssertEqual(h.cloud.createdServerBodies[0]["location"] as? String, "hel1")
        XCTAssertEqual(h.states.all()[0].location, "hel1")
    }

    func testEveryLocationUnavailableFailsAndCanBeCancelledCleanly() async throws {
        let h = SetupHarness()
        h.cloud.unavailableLocations = ["fsn1", "nbg1", "hel1"]
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(f.title, "Hetzner problem")
        XCTAssertFalse(f.canRetry)
        await c.cancel()
        XCTAssertEqual(c.step, .welcome)
        XCTAssertEqual(h.cloud.tunnels.count, 0)
        XCTAssertEqual(h.cloud.dns.count, 0)
        XCTAssertEqual(h.cloud.firewalls.count, 0)
        XCTAssertEqual(h.cloud.userTokens.count, 0)
        XCTAssertTrue(h.states.all().isEmpty)
    }

    func testResourceLimitMessage() async throws {
        let h = SetupHarness()
        h.cloud.limitExceeded = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail() }
        XCTAssertTrue(f.message.contains("limit"))
    }

    // MARK: Health and pairing failures

    func testHealthzTimeoutThenRetryKeepsWaitingWithoutRecreating() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(f.title, "The server did not come up")
        XCTAssertTrue(f.canRetry)
        XCTAssertGreaterThanOrEqual(h.cloud.now.timeIntervalSince(h.states.all()[0].serverCreatedAt!), 25 * 60)

        h.cloud.neverHealthy = false
        await c.retry()
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1)
        XCTAssertEqual(h.cloud.count("POST api.hetzner.cloud/v1/firewalls"), 1)
    }

    func testPairingFailureIsReportedAndRetryable() async throws {
        let h = SetupHarness()
        h.cloud.pairStatus = 429
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(f.title, "Pairing failed")
        XCTAssertTrue(f.canRetry)
        XCTAssertTrue(h.profiles.saved.isEmpty)
        h.cloud.pairStatus = 200
        await c.retry()
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1, "retry only re-pairs")
    }

    func testRejectedCodeIsNotRetryable() async throws {
        let h = SetupHarness()
        h.cloud.pairStatus = 401
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail() }
        XCTAssertFalse(f.canRetry)
    }

    // MARK: Resume after the app is killed

    /// Kill the app at one request, start a fresh coordinator on the same stores, and finish.
    private func killAndResume(at key: String, file: StaticString = #filePath, line: UInt = #line) async throws -> SetupHarness {
        let h = SetupHarness()
        h.cloud.dropOnce = [key]
        let c1 = h.coordinator()
        _ = await h.walkToLLM(c1)
        await c1.submitLLM(provider: .anthropic, key: "sk-KEY")
        guard case .failed = c1.step else { XCTFail("expected a failure at \(key), got \(c1.step)", file: file, line: line); return h }

        // "relaunch": a new coordinator reads the persisted record
        let c2 = h.coordinator()
        guard case .failed(let f) = c2.step else { XCTFail("fresh coordinator should offer to continue", file: file, line: line); return h }
        XCTAssertEqual(f.title, "Setup was interrupted", file: file, line: line)
        XCTAssertEqual(c2.hostnamePreview, "agent.example.com", file: file, line: line)
        await c2.retry()
        XCTAssertEqual(c2.step, .done(serverName: "agent.example.com"), "after kill at \(key)", file: file, line: line)

        // nothing was created twice
        XCTAssertEqual(h.cloud.tunnels.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.cloud.dns.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.cloud.userTokens.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.cloud.firewalls.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.cloud.servers.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1, key, file: file, line: line)
        XCTAssertEqual(h.profiles.saved.count, 1, key, file: file, line: line)
        return h
    }

    func testResumeAfterKillAtEachStep() async throws {
        for key in [
            "POST api.cloudflare.com/client/v4/accounts/acct1/cfd_tunnel",          // creating the tunnel
            "GET api.cloudflare.com/client/v4/accounts/acct1/cfd_tunnel/tun100/token",
            "POST api.cloudflare.com/client/v4/user/tokens",                         // minting the agent token
            "POST api.hetzner.cloud/v1/firewalls",
            "POST api.hetzner.cloud/v1/servers",
            "POST agent.example.com/pair/complete",
        ] {
            _ = try await killAndResume(at: key)
        }
    }

    func testResumeKeepsAgentTokenAcrossKillAfterMint() async throws {
        // killed at the firewall: the token was minted, so it must be reused in the user data
        let h = try await killAndResume(at: "POST api.hetzner.cloud/v1/firewalls")
        let ud = h.cloud.createdServerBodies[0]["user_data"] as! String
        let boot = String(decoding: Data(base64Encoded: ud.components(separatedBy: "content: ")[1].components(separatedBy: "\n")[0])!, as: UTF8.self)
        XCTAssertTrue(boot.contains("AGENT-API-TOKEN-utok"))
        XCTAssertTrue(boot.contains("CONNECTOR-TOKEN-tun"), "connector token is fetched again on resume, never stored")
    }

    func testStateRecordHoldsNoSecrets() async throws {
        let h = SetupHarness()
        h.cloud.dropOnce = ["POST api.hetzner.cloud/v1/servers"]
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .anthropic, key: "sk-SECRETKEY")
        let enc = try JSONEncoder().encode(h.states.all())
        let text = String(decoding: enc, as: UTF8.self)
        for s in ["sk-SECRETKEY", "CONNECTOR-TOKEN", "AGENT-API-TOKEN", "HZ-TOKEN-123", "cf-access", "cf-refresh"] {
            XCTAssertFalse(text.contains(s), s)
        }
        XCTAssertNil(h.secrets.allValues.first { $0.contains("CONNECTOR") })
    }

    func testServerDeletedBehindOurBackIsRecreatedOnResume() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        h.cloud.removeServerBehindBack()
        h.cloud.neverHealthy = false
        await c.retry()
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.createdServerBodies.count, 2)
        XCTAssertEqual(h.cloud.tunnels.count, 1)
    }

    // MARK: Cloudflare token rotation

    func testRefreshTokenRotationIsPersistedBeforeUse() async throws {
        let cloud = FakeCloud()
        let store = InMemoryCloudflareTokenStore(CloudflareToken(accessToken: "old", refreshToken: "r1", expiresAt: cloud.now.addingTimeInterval(-10), scope: "dns.write"))
        let session = CloudflareSession(oauth: CloudflareOAuth(transport: cloud, now: { cloud.now }), store: store, now: { cloud.now })
        async let a = session.accessToken()
        async let b = session.accessToken()
        let (x, y) = try await (a, b)
        XCTAssertEqual(x, "cf-access"); XCTAssertEqual(y, "cf-access")
        XCTAssertEqual(store.load()?.accessToken, "cf-access")
        XCTAssertEqual(store.load()?.refreshToken, "cf-refresh")
        XCTAssertEqual(cloud.count("POST dash.cloudflare.com"), 1, "concurrent callers share one refresh")
    }

    func testExpiredRefreshAsksToSignInAgainAndRetryResumes() async throws {
        let h = SetupHarness()
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        // Cloudflare ends the session before provisioning starts: expired, nothing to refresh with.
        h.cfTokens.save(CloudflareToken(accessToken: "x", refreshToken: nil, expiresAt: .distantPast, scope: "dns.write user-api-tokens.write"))
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed(let f) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(f.title, "Cloudflare sign-in expired")
        XCTAssertTrue(f.canRetry)
        XCTAssertEqual(h.cloud.tunnels.count, 0)
        await c.retry()
        XCTAssertEqual(c.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.presenter.urls.count, 2, "signed in once at the start and once again")
    }

    func testResumeAfterKillWhileWaitingForTheServer() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        var env1 = h.env()
        let polls = Counter()
        let cloud = h.cloud
        env1.sleep = { s in if polls.next() == 3 { throw CancellationError() }; cloud.advance(s) }
        let c1 = ServerSetupCoordinator(environment: env1)
        _ = await h.walkToLLM(c1)
        await c1.submitLLM(provider: .deepseek, key: "k")
        guard case .provisioning = c1.step else { return XCTFail("\(c1.step)") }   // the "process" died mid-wait
        h.cloud.neverHealthy = false
        let c2 = h.coordinator()
        await c2.retry()
        XCTAssertEqual(c2.step, .done(serverName: "agent.example.com"))
        XCTAssertEqual(h.cloud.createdServerBodies.count, 1)
    }

    // MARK: Cancel

    func testCancelCleansUpInReverseOrderAndToleratesGoneResources() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        guard case .failed = c.step else { return XCTFail() }
        let before = h.cloud.allRequestLog.count
        await c.cancel()
        XCTAssertEqual(c.step, .welcome)
        XCTAssertNil(c.hostnamePreview)
        XCTAssertEqual(h.cloud.servers.count + h.cloud.firewalls.count + h.cloud.tunnels.count + h.cloud.dns.count + h.cloud.userTokens.count, 0)
        XCTAssertTrue(h.states.all().isEmpty)
        XCTAssertNil(h.secrets.get(.hetznerToken, scope: nil))
        XCTAssertNil(h.cfTokens.load())

        let order = h.cloud.allRequestLog[before...].filter { $0.hasPrefix("DELETE") }
        func idx(_ p: String) -> Int? { order.firstIndex { $0.contains(p) } }
        let server = idx("/servers/"), fw = idx("/firewalls/"), tunnel = idx("/cfd_tunnel/tun"), dns = idx("/dns_records/"), tok = idx("/user/tokens/")
        XCTAssertNotNil(server); XCTAssertNotNil(fw); XCTAssertNotNil(tunnel)
        XCTAssertLessThan(server!, fw!)
        XCTAssertLessThan(fw!, tunnel!)
        XCTAssertLessThan(tunnel!, dns!)
        XCTAssertLessThan(dns!, tok!)
        XCTAssertGreaterThan(order.filter { $0.contains("/firewalls/") }.count, 1, "firewall deletion retried while still attached")
    }

    func testCancelAfterPartialFailureFindsResourcesByName() async throws {
        // killed right after Hetzner created the server, before the id was recorded
        let h = SetupHarness()
        h.cloud.dropOnce = ["POST api.hetzner.cloud/v1/firewalls"]
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        // pretend the create reached Hetzner but the app died before recording the firewall id
        var s = h.states.all()[0]
        s.firewallID = nil
        h.states.save(s)
        _ = try await HetznerClient(transport: h.cloud, token: "HZ").createFirewall(name: s.firewallName, labels: HetznerClient.ownLabels(serverName: s.serverName))
        let c2 = h.coordinator()
        await c2.cancel()
        XCTAssertEqual(c2.step, .welcome)
        XCTAssertEqual(h.cloud.firewalls.count, 0)
        XCTAssertEqual(h.cloud.tunnels.count, 0)
    }

    func testCancelBeforeAnythingWasCreatedJustResets() async throws {
        let h = SetupHarness()
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.cancel()
        XCTAssertEqual(c.step, .welcome)
        XCTAssertEqual(h.cloud.count("DELETE"), 0)
        XCTAssertNil(h.secrets.get(.hetznerToken, scope: nil))
    }

    func testCleanupFailureIsRetryable() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        h.cloud.dropOnce = ["DELETE api.cloudflare.com/client/v4/accounts/acct1/cfd_tunnel/tun100"]
        await c.cancel()
        guard case .failed(let f) = c.step else { return XCTFail("\(c.step)") }
        XCTAssertEqual(f.title, "Could not remove everything")
        XCTAssertTrue(f.canRetry)
        await c.retry()
        XCTAssertEqual(c.step, .welcome)
        XCTAssertEqual(h.cloud.tunnels.count, 0)
    }

    // MARK: Secrets never leak

    func testSecretsNeverAppearInFailureTextOrDescriptions() async throws {
        let h = SetupHarness()
        h.cloud.neverHealthy = true
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .anthropic, key: "sk-ant-TOPSECRET")
        guard case .failed(let f) = c.step else { return XCTFail() }
        let shown = [f.title, f.message, "\(f)", "\(c.step)", c.notice ?? "", c.inputError ?? ""].joined()
        for s in ["sk-ant-TOPSECRET", "HZ-TOKEN-123", "CONNECTOR-TOKEN", "AGENT-API-TOKEN", "cf-access", "cf-refresh"] {
            XCTAssertFalse(shown.contains(s), s)
        }
        XCTAssertFalse("\(h.cfTokens.load()!)".contains("cf-access"))
        XCTAssertFalse("\(BootConfig(llmKey: "sk-ant-TOPSECRET"))".contains("TOPSECRET"))
    }

    func testScrubberRemovesSecretsFromMessages() {
        let m = SetupFailureMapper(scrubber: SecretScrubber(secrets: ["SECRET-VALUE"]))
        let (f, _) = m.map(CloudflareAPIError.api(status: 400, messages: ["bad token SECRET-VALUE here"]))
        XCTAssertFalse(f.message.contains("SECRET-VALUE"))
        XCTAssertTrue(f.message.contains("<redacted>"))
    }

    func testHetznerTokenOnlyTravelsAsBearer() async throws {
        let h = SetupHarness()
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        XCTAssertTrue(h.cloud.secretsSeenInHeaders.allSatisfy { $0 == "Bearer HZ-TOKEN-123" })
        XCTAssertFalse(h.cloud.allRequestLog.contains { $0.contains("HZ-TOKEN") })
    }
}

// MARK: - Removal

@MainActor
final class ServerRemovalTests: XCTestCase {
    private func setUpServer(_ h: SetupHarness) async -> UUID {
        let c = h.coordinator()
        _ = await h.walkToLLM(c)
        await c.submitLLM(provider: .deepseek, key: "k")
        return h.states.all()[0].profileID!
    }

    func testRemovesEverythingAndTheProfile() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        XCTAssertEqual(r.step, .confirm)
        await r.remove()
        XCTAssertEqual(r.step, .done)
        XCTAssertEqual(h.cloud.servers.count + h.cloud.firewalls.count + h.cloud.tunnels.count + h.cloud.dns.count + h.cloud.userTokens.count, 0)
        XCTAssertEqual(h.profiles.deleted, [pid])
        XCTAssertTrue(h.states.all().isEmpty)
    }

    func testPromptsForMissingTokens() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        h.secrets.set(nil, .hetznerToken, scope: nil)
        h.cfTokens.clear()
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        guard case .failed(let f) = r.step else { return XCTFail("\(r.step)") }
        XCTAssertTrue(f.canRetry)

        var askedHetzner = 0, askedCF = 0
        r.requestHetznerToken = { askedHetzner += 1; return "HZ-AGAIN" }
        r.requestCloudflareSignIn = {
            askedCF += 1
            h.cfTokens.save(CloudflareToken(accessToken: "a", refreshToken: "r", expiresAt: h.cloud.now.addingTimeInterval(3000), scope: "dns.write"))
            return true
        }
        await r.remove()
        XCTAssertEqual(r.step, .done)
        XCTAssertEqual(askedHetzner, 1); XCTAssertEqual(askedCF, 1)
    }

    func testInvalidHetznerTokenWhilePromptedFails() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        h.secrets.set(nil, .hetznerToken, scope: nil)
        h.cloud.hetznerTokenValid = false
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        r.requestHetznerToken = { "BADTOKEN" }
        await r.remove()
        guard case .failed(let f) = r.step else { return XCTFail() }
        XCTAssertFalse(f.message.contains("BADTOKEN"))
        XCTAssertEqual(h.cloud.servers.count, 1)
    }

    func testUnknownProfileIsRefused() async {
        let h = SetupHarness()
        let r = ServerRemovalCoordinator(profileID: UUID(), environment: h.env())
        await r.remove()
        guard case .failed(let f) = r.step else { return XCTFail() }
        XCTAssertFalse(f.canRetry)
    }

    func testAlreadyGoneResourcesAreFine() async throws {
        let h = SetupHarness()
        let pid = await setUpServer(h)
        h.cloud.removeServerBehindBack()
        let r = ServerRemovalCoordinator(profileID: pid, environment: h.env())
        await r.remove()
        XCTAssertEqual(r.step, .done)
    }
}

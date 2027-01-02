import XCTest
@testable import Bordo

// One GitHub sign-in for Bordo's builds and the chat agent: the switch next to the login, the one-time
// add after connecting, the fix for a server with its own token, and that the catalog row agrees.

private let noWait: Sleeper = { _ in }

private func ghServer(auth: String = "github", state: String = "connected", error: String = "") -> MCPServer {
    MCPServer(json: ["name": "github", "url": "https://api.githubcopilot.com/mcp/", "source": "app",
                     "state": .string(state), "tools": .number(41), "error": .string(error), "auth": .string(auth)])
}

/// What the fake agent remembers between calls: the server list and every add it was asked for.
private final class World: @unchecked Sendable {
    var servers: [MCPServer] = []
    /// The token each add carried (nil: Bordo's login).
    var adds: [String?] = []
}

private final class Flag: @unchecked Sendable { var value = false }

@MainActor
private func wire(_ api: FakeConnectAPI, _ w: World, addState: String = "connected", addError: String = "") {
    api.serversFn = { w.servers }
    api.addCatalogFn = { id, token in
        w.adds.append(token)
        let s = ghServer(auth: token == nil ? "github" : "header", state: addState, error: addError)
        w.servers.removeAll { $0.name == id }
        w.servers.append(s)
        return s
    }
    api.deleteFn = { name in w.servers.removeAll { $0.name == name } }
}

@MainActor
private func makeAccess(_ api: FakeConnectAPI, flag: Flag = Flag()) -> (access: GitHubAgentAccessModel, mcp: MCPListModel) {
    let mcp = MCPListModel(api: api) { _, _ in throw OAuthCancelled() }
    let access = GitHubAgentAccessModel(api: api, mcp: mcp, declined: FlagStore(get: { flag.value }, set: { flag.value = $0 }))
    return (access, mcp)
}

private let notConnected = CatalogAddError(status: 409, message: "GitHub is not connected yet: connect it first", code: "github_not_connected")

@MainActor
final class GitHubAgentAccessTests: XCTestCase {
    override func setUp() { GitHubConnectModel.pending = nil }
    override func tearDown() { GitHubConnectModel.pending = nil }

    private func adds(_ api: FakeConnectAPI) -> Int { api.calls.filter { $0 == "addCatalog:github" }.count }

    // MARK: Already connected elsewhere (the chat, the CLI)

    func testAnExistingGitHubLoginGivesTheAgentAccessWithoutAFlowOnThisPhone() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        let (access, _) = makeAccess(api)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }
        await gh.load()
        XCTAssertTrue(access.isOn, "connected and never declined: the switch is on by itself")
        XCTAssertEqual(adds(api), 1)
        await gh.load(); await gh.load()
        XCTAssertEqual(adds(api), 1, "refreshing does not add it again")
    }

    func testAPersonWhoSwitchedItOffStaysOff() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        let flag = Flag(); flag.value = true
        let (access, _) = makeAccess(api, flag: flag)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }
        await gh.load()
        XCTAssertFalse(access.isOn)
        XCTAssertEqual(adds(api), 0)
    }

    // MARK: Connecting adds access once

    func testBrowserConnectAddsTheAgentServerOnceAndNotAgainOnRefresh() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        var connected = false
        api.githubStatusFn = { GitHubStatus(connected: connected, deviceReady: true, login: connected ? "octocat" : nil) }
        api.deviceStatusFn = { connected = true; return DeviceStatus(kind: .connected, login: "octocat") }
        let (access, _) = makeAccess(api)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }

        await gh.load()
        await gh.begin()
        let ended = await gh.pollOnce()
        XCTAssertTrue(ended)
        XCTAssertEqual(adds(api), 1)
        XCTAssertEqual(w.adds.count, 1); XCTAssertNil(w.adds[0], "Bordo's login, no token")
        XCTAssertTrue(access.isOn)
        XCTAssertEqual(access.notice, "The chat agent can now use GitHub.")
        XCTAssertNil(access.error)

        await gh.load(); await gh.load(); await gh.load() // plain refreshes are not connect events
        XCTAssertEqual(adds(api), 1)
        XCTAssertEqual(gh.phase, .connected(login: "octocat", warning: nil))
    }

    func testSavingATokenAlsoAddsIt() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        var connected = false
        api.githubStatusFn = { GitHubStatus(connected: connected, deviceReady: false, login: connected ? "octocat" : nil) }
        api.saveTokenFn = { _ in connected = true; return ("octocat", nil) }
        let (access, _) = makeAccess(api)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }
        await gh.load()
        gh.token = "ghp_pasted"
        await gh.saveToken()
        XCTAssertEqual(adds(api), 1)
        XCTAssertTrue(access.isOn)
        XCTAssertEqual(gh.token, "", "the pasted token is gone from the field")
    }

    func testAFlowThatFinishedWhileTheAppWasAwayStillAddsIt() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        let (access, _) = makeAccess(api)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }
        // The code was shown, the person went to github.com, the screen was rebuilt: a flow is still recorded.
        GitHubConnectModel.pending = .init(start: DeviceStart(userCode: "ABCD-1234", verificationURI: "https://github.com/login/device"),
                                           deadline: Date().addingTimeInterval(600))
        await gh.load()
        XCTAssertEqual(adds(api), 1)
        XCTAssertNil(GitHubConnectModel.pending)
        await gh.load()
        XCTAssertEqual(adds(api), 1, "only the first load after the flow counts")
    }

    func testAddingFailureLeavesTheSwitchOffAndGitHubConnected() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        api.addCatalogFn = { _, _ in throw CatalogAddError(status: 502, message: "could not ask the control plane", code: nil) }
        let (access, _) = makeAccess(api)
        let gh = GitHubConnectModel(api: api, sleep: noWait)
        gh.onConnected = { await access.autoEnableAfterConnect() }
        GitHubConnectModel.pending = .init(start: DeviceStart(userCode: "X", verificationURI: "https://github.com/login/device"), deadline: Date().addingTimeInterval(600))
        await gh.load()
        XCTAssertFalse(access.isOn, "switch stays off")
        XCTAssertEqual(access.error, "could not ask the control plane")
        XCTAssertNil(access.notice)
        XCTAssertEqual(gh.phase, .connected(login: "octocat", warning: nil), "the GitHub connection is never undone")
        XCTAssertNil(gh.error)
    }

    func testTurningItOffOnPurposeIsRespectedWhenGitHubIsConnectedAgain() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer()]
        let flag = Flag()
        let (access, _) = makeAccess(api, flag: flag)
        await access.mcp.load()
        await access.toggle(to: false)
        await access.confirmDisable()
        XCTAssertTrue(flag.value)
        await access.autoEnableAfterConnect()
        XCTAssertEqual(adds(api), 0, "an explicit off is not overridden")
        await access.toggle(to: true)
        XCTAssertEqual(adds(api), 1)
        XCTAssertFalse(flag.value, "turning it on clears the choice")
    }

    func testAutoAddDoesNothingWhenTheServerAlreadyExists() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer()]
        let (access, _) = makeAccess(api)
        await access.autoEnableAfterConnect()
        XCTAssertEqual(adds(api), 0)
        XCTAssertNil(access.notice)
    }

    // MARK: The switch

    func testSwitchOnAddsWithBordosLoginAndNoToken() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        let (access, _) = makeAccess(api)
        XCTAssertFalse(access.isOn)
        await access.toggle(to: true)
        XCTAssertEqual(w.adds.count, 1); XCTAssertNil(w.adds[0])
        XCTAssertTrue(access.isOn)
        XCTAssertNil(access.error)
    }

    func testSwitchOffAsksFirstAndOnlyThenDeletes() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer()]
        let (access, _) = makeAccess(api)
        await access.mcp.load()
        await access.toggle(to: false)
        XCTAssertTrue(access.confirmRemove)
        XCTAssertFalse(api.calls.contains("delete:github"), "nothing is removed before the person confirms")
        access.cancelRemove()
        XCTAssertFalse(access.confirmRemove)
        XCTAssertTrue(access.isOn)

        await access.toggle(to: false)
        await access.confirmDisable()
        XCTAssertEqual(api.calls.filter { $0 == "delete:github" }.count, 1)
        XCTAssertFalse(access.isOn)
        XCTAssertNil(access.error)
    }

    func testAFailedRemoveKeepsTheSwitchOnAndShowsTheMessage() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer()]
        api.deleteFn = { _ in throw FakeConnectAPI.Boom() }
        let (access, _) = makeAccess(api)
        await access.mcp.load()
        await access.toggle(to: false)
        await access.confirmDisable()
        XCTAssertTrue(access.isOn)
        XCTAssertEqual(access.error, "boom")
    }

    func testAFailedAddPutsTheSwitchBack() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.addCatalogFn = { _, _ in throw CatalogAddError(status: 502, message: "the agent could not reach the control plane", code: nil) }
        let (access, _) = makeAccess(api)
        await access.toggle(to: true)
        XCTAssertFalse(access.isOn)
        XCTAssertEqual(access.error, "the agent could not reach the control plane")
    }

    // MARK: The agent says the login is missing

    func testNotConnectedCodeDisablesTheSwitchUntilTheLoginIsBack() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.addCatalogFn = { _, _ in throw notConnected }
        let (access, _) = makeAccess(api)
        XCTAssertTrue(access.canToggle)
        await access.toggle(to: true)
        XCTAssertFalse(access.isOn)
        XCTAssertTrue(access.loginMissing)
        XCTAssertFalse(access.canToggle, "the switch is disabled, not left to fail again")
        XCTAssertEqual(access.error, "GitHub is not connected yet: connect it first")

        wire(api, w) // the person connects GitHub again: the next connect event clears it and adds the server
        await access.autoEnableAfterConnect()
        XCTAssertFalse(access.loginMissing)
        XCTAssertTrue(access.canToggle)
        XCTAssertTrue(access.isOn)
    }

    func testAnAlreadyThereAnswerIsNotShownAsAnError() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.addCatalogFn = { _, _ in
            w.servers = [ghServer()] // the catalog added it a moment ago
            throw CatalogAddError(status: 409, message: "a server with that name already exists", code: nil)
        }
        let (access, _) = makeAccess(api)
        await access.toggle(to: true)
        XCTAssertNil(access.error)
        XCTAssertTrue(access.isOn)
    }

    // MARK: A server with its own token

    func testAServerWithItsOwnTokenOffersTheSwitchAndTheSwitchReplacesIt() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer(auth: "header")]
        let (access, _) = makeAccess(api)
        await access.mcp.load()
        XCTAssertTrue(access.usesSeparateToken)
        await access.switchToBordoLogin()

        let relevant = api.calls.filter { $0 == "delete:github" || $0 == "addCatalog:github" }
        XCTAssertEqual(relevant, ["delete:github", "addCatalog:github"], "delete first (the agent refuses a second server with the same name), then add")
        XCTAssertNil(w.adds.last ?? "x", "added without a token")
        XCTAssertFalse(access.usesSeparateToken)
        XCTAssertEqual(access.server?.auth, .github)
        XCTAssertNil(access.error)
    }

    func testSwitchingDoesNothingWhenTheServerAlreadyUsesTheLogin() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer()]
        let (access, _) = makeAccess(api)
        await access.mcp.load()
        XCTAssertFalse(access.usesSeparateToken)
        await access.switchToBordoLogin()
        XCTAssertFalse(api.calls.contains("delete:github"))
    }

    func testFailureAfterTheDeleteIsReportedAndLeavesTheSwitchOff() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer(auth: "header")]
        api.addCatalogFn = { _, _ in throw CatalogAddError(status: 502, message: "no route", code: nil) }
        let (access, _) = makeAccess(api)
        await access.mcp.load()
        await access.switchToBordoLogin()
        XCTAssertFalse(access.isOn)
        XCTAssertTrue(access.error?.contains("no route") == true)
    }

    // MARK: The token fallback

    func testARejectedLoginOffersATokenAndTheTokenIsClearedBeforeItIsSent() async {
        let api = FakeConnectAPI(), w = World()
        wire(api, w, addState: "needs_auth", addError: "GitHub's MCP server did not accept the token. Use a personal access token instead.")
        let (access, _) = makeAccess(api)
        await access.toggle(to: true)
        XCTAssertTrue(access.isOn)
        XCTAssertTrue(access.needsAttention)
        XCTAssertTrue(access.attentionMessage?.contains("personal access token") == true)

        var fieldWhenSent: String?
        api.addCatalogFn = { id, token in
            fieldWhenSent = access.token
            w.adds.append(token)
            let s = ghServer(auth: "header")
            w.servers.removeAll { $0.name == id }; w.servers.append(s)
            return s
        }
        access.token = "ghp_secret"
        await access.replaceWithToken()
        XCTAssertEqual(fieldWhenSent, "", "the field was emptied before the request left")
        XCTAssertEqual(w.adds.last ?? nil, "ghp_secret")
        XCTAssertEqual(access.token, "")
        XCTAssertTrue(api.calls.contains("delete:github"), "the stale server is removed first")
        XCTAssertFalse(access.needsAttention)
    }

    func testNoCredentialIsKeptAfterAFailedTokenAdd() async {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.addCatalogFn = { _, _ in throw CatalogAddError(status: 400, message: "bad token", code: nil) }
        let (access, _) = makeAccess(api)
        access.token = "ghp_secret"
        await access.replaceWithToken()
        XCTAssertEqual(access.token, "")
        XCTAssertEqual(access.error, "bad token")
    }

    // MARK: The catalog agrees with the switch

    func testTheCatalogRowFollowsTheSwitch() async throws {
        let api = FakeConnectAPI(), w = World(); wire(api, w)
        api.catalogFn = {
            let installed = w.servers.contains { $0.name == "github" }
            return [try XCTUnwrap(CatalogEntry(json: ["id": "github", "name": "GitHub", "description": "", "category": "Code & DevOps", "auth": "github",
                                                       "url": "https://api.githubcopilot.com/mcp/", "installed": .bool(installed)]))]
        }
        let (access, mcp) = makeAccess(api)
        let catalog = CatalogModel(api: api, mcp: mcp)
        await catalog.load()
        let entry = try XCTUnwrap(catalog.entries.first)
        XCTAssertEqual(catalog.status(of: entry), .available)

        await access.toggle(to: true)
        XCTAssertEqual(catalog.status(of: entry), .connected(tools: 41), "the row reads the same list the switch changed")

        await access.toggle(to: false); await access.confirmDisable()
        await catalog.load()
        XCTAssertEqual(catalog.status(of: try XCTUnwrap(catalog.entries.first)), .available)
    }

    func testTappingAnAlreadyAddedGitHubRowChangesNothing() async throws {
        let api = FakeConnectAPI(), w = World(); wire(api, w); w.servers = [ghServer(auth: "header")]
        api.catalogFn = {
            [try XCTUnwrap(CatalogEntry(json: ["id": "github", "name": "GitHub", "description": "", "category": "Code & DevOps", "auth": "github",
                                               "url": "https://api.githubcopilot.com/mcp/", "installed": true, "state": "connected"]))]
        }
        let (_, mcp) = makeAccess(api)
        let catalog = CatalogModel(api: api, mcp: mcp)
        await catalog.load()
        let before = api.calls.count
        await catalog.tap(try XCTUnwrap(catalog.entries.first))
        let after = Array(api.calls.dropFirst(before))
        XCTAssertFalse(after.contains { $0.hasPrefix("delete") || $0.hasPrefix("addCatalog") }, "no removal or re-add from a tap: \(after)")
    }
}

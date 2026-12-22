import XCTest
import SwiftUI
@testable import Bordo

// Test-only literals so fixtures read like the JSON they stand for.
extension JSON: ExpressibleByIntegerLiteral, ExpressibleByBooleanLiteral {
    public init(integerLiteral value: Int) { self = .number(Double(value)) }
    public init(booleanLiteral value: Bool) { self = .bool(value) }
}

/// A scripted agent. Each endpoint is a closure so a test sets only what it cares about.
final class FakeConnectAPI: ConnectAPI, @unchecked Sendable {
    struct Boom: LocalizedError { var errorDescription: String? { "boom" } }

    var githubStatusFn: () throws -> GitHubStatus = { GitHubStatus(connected: false, deviceReady: true) }
    var deviceStartFn: () throws -> DeviceStart = { DeviceStart(userCode: "ABCD-1234", verificationURI: "https://github.com/login/device", expiresIn: 900, interval: 5) }
    var deviceStatusFn: () throws -> DeviceStatus = { DeviceStatus(kind: .pending) }
    var saveTokenFn: (String) throws -> (String?, String?) = { _ in ("octocat", nil) }
    var serversFn: () throws -> [MCPServer] = { [] }
    var catalogFn: () throws -> [CatalogEntry] = { [] }
    var addCatalogFn: (String, String?) throws -> MCPServer = { id, _ in MCPServer(json: ["name": .string(id), "url": .string("https://mcp.example.com/\(id)"), "source": "app", "state": "connected"]) }
    var addFn: (JSON) throws -> MCPServer = { body in MCPServer(json: ["name": body["name"], "url": body["url"], "source": "app", "state": "connected"]) }
    var deleteFn: (String) throws -> Void = { _ in }
    var reconnectFn: (String) throws -> MCPServer = { n in MCPServer(json: ["name": .string(n), "state": "connected"]) }
    var oauthStartFn: (String, String) throws -> OAuthStart = { _, _ in
        OAuthStart(json: ["authorization_url": "https://auth.example.com/authorize?x=1", "state": "st-1", "expires_in": 600])
    }
    var oauthCompleteFn: (String, String?, String?, String?) throws -> MCPServer = { _, _, _, _ in
        MCPServer(json: ["name": "google", "url": "https://mcp.example.com", "source": "app", "state": "connected", "tools": 7])
    }
    var secretsFn: () throws -> OpsSecrets = { OpsSecrets(json: [:]) }
    var statusFn: () throws -> OpsStatus = { OpsStatus(json: [:]) }
    var restartFn: ([String]) throws -> Void = { _ in }
    var updateStatusFn: () throws -> UpdateStatus = { UpdateStatus(json: [:]) }
    var updateApplyFn: (String?) throws -> Void = { _ in }
    var updateRollbackFn: () throws -> Void = {}

    private(set) var calls: [String] = []
    private let lock = NSLock()
    private func rec(_ s: String) { lock.lock(); calls.append(s); lock.unlock() }

    func githubStatus() async throws -> GitHubStatus { rec("githubStatus"); return try githubStatusFn() }
    func githubDeviceStart() async throws -> DeviceStart { rec("deviceStart"); return try deviceStartFn() }
    func githubDeviceStatus() async throws -> DeviceStatus { rec("deviceStatus"); return try deviceStatusFn() }
    func githubSaveToken(_ token: String) async throws -> (login: String?, warning: String?) { rec("saveToken"); let r = try saveTokenFn(token); return (r.0, r.1) }
    func mcpServers() async throws -> [MCPServer] { rec("servers"); return try serversFn() }
    func mcpCatalog() async throws -> [CatalogEntry] { rec("catalog"); return try catalogFn() }
    func mcpAddFromCatalog(id: String, token: String?) async throws -> MCPServer { rec("addCatalog:\(id)"); return try addCatalogFn(id, token) }
    func mcpAdd(_ body: JSON) async throws -> MCPServer { rec("add"); return try addFn(body) }
    func mcpDelete(_ name: String) async throws { rec("delete:\(name)"); try deleteFn(name) }
    func mcpReconnect(_ name: String) async throws -> MCPServer { rec("reconnect:\(name)"); return try reconnectFn(name) }
    func mcpOAuthStart(name: String, redirectURI: String) async throws -> OAuthStart { rec("oauthStart:\(name)"); return try oauthStartFn(name, redirectURI) }
    func mcpOAuthComplete(state: String, code: String?, error: String?, errorDescription: String?) async throws -> MCPServer {
        rec("oauthComplete"); return try oauthCompleteFn(state, code, error, errorDescription)
    }
    func opsSecrets() async throws -> OpsSecrets { rec("secrets"); return try secretsFn() }
    func opsStatus() async throws -> OpsStatus { rec("opsStatus"); return try statusFn() }
    func updateStatus() async throws -> UpdateStatus { rec("updateStatus"); return try updateStatusFn() }
    func updateApply(version: String?) async throws { rec("updateApply:\(version ?? "")"); try updateApplyFn(version) }
    func updateRollback() async throws { rec("updateRollback"); try updateRollbackFn() }
    func opsRestart(_ services: [String]) async throws { rec("restart:\(services.joined(separator: ","))"); try restartFn(services) }
}

private let noSleep: Sleeper = { _ in }

// MARK: - Parsing

final class ConnectParsingTests: XCTestCase {
    func testGitHubStatusCombinesSetupAndGithubStatus() {
        let s = GitHubStatus(setup: JSON.parse(#"{"configured":true,"github_connected":true,"github_device_ready":true}"#)!,
                             github: JSON.parse(#"{"user_authorized":true,"user_token":{"login":"octocat","valid":true,"hint":"ghu_1234"}}"#)!)
        XCTAssertEqual(s, GitHubStatus(connected: true, deviceReady: true, login: "octocat", tokenValid: true))
    }

    func testGitHubStatusToleratesMissingFields() {
        let s = GitHubStatus(setup: JSON.parse("{}")!, github: .null)
        XCTAssertEqual(s, GitHubStatus(connected: false, deviceReady: false, login: nil, tokenValid: nil))
        // the setup answer is missing but the token endpoint says authorized
        XCTAssertTrue(GitHubStatus(setup: .null, github: JSON.parse(#"{"user_authorized":true}"#)!).connected)
    }

    func testDeviceStartAndLinkSafety() {
        let d = DeviceStart(json: JSON.parse(#"{"user_code":"WDJB-MJHT","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}"#)!)
        XCTAssertEqual(d.userCode, "WDJB-MJHT"); XCTAssertEqual(d.expiresIn, 900)
        XCTAssertEqual(d.verificationURL?.host, "github.com")
        XCTAssertNil(DeviceStart(userCode: "x", verificationURI: "javascript:alert(1)").verificationURL)
        XCTAssertNil(DeviceStart(userCode: "x", verificationURI: "http://github.com/login/device").verificationURL, "only https is linked")
        XCTAssertEqual(DeviceStart(json: .null).expiresIn, 900, "defaults apply when the field is missing")
    }

    func testDeviceStatusKinds() {
        for (raw, kind) in [("pending", DeviceStatus.Kind.pending), ("connected", .connected), ("expired", .expired), ("denied", .denied),
                            ("error", .error), ("idle", .idle), ("", .idle), ("weird", .unknown("weird"))] {
            XCTAssertEqual(DeviceStatus(json: ["status": .string(raw)]).kind, kind, raw)
        }
        let c = DeviceStatus(json: JSON.parse(#"{"status":"connected","login":"octocat","warning":"w"}"#)!)
        XCTAssertEqual(c.login, "octocat"); XCTAssertEqual(c.warning, "w"); XCTAssertNil(c.error)
    }

    func testMCPServerAllStatesAndUnknowns() {
        let known = ["connected": MCPState.connected, "connecting": .connecting, "restarting": .restarting,
                     "failed": .failed, "disabled": .disabled, "needs_auth": .needsAuth]
        for (raw, st) in known { XCTAssertEqual(MCPServer(json: ["name": "a", "state": .string(raw)]).state, st, raw) }
        let odd = MCPServer(json: ["name": "a", "state": "quantum"])
        XCTAssertEqual(odd.state, .unknown("quantum")); XCTAssertEqual(odd.state.label, "quantum")
        let s = MCPServer(json: JSON.parse(#"{"name":"google","url":"https://mcp.x","transport":"http","source":"app","state":"needs_auth","error":"","tools":0,"auth":"oauth","auto_approve":false}"#)!)
        XCTAssertTrue(s.needsSignIn); XCTAssertTrue(s.canDelete); XCTAssertEqual(s.auth, .oauth)
        let file = MCPServer(json: ["name": "x", "source": "file"])
        XCTAssertFalse(file.canDelete, "servers from mcp.json are not removable from the app")
        XCTAssertEqual(file.tools, 0); XCTAssertEqual(file.auth, .none); XCTAssertEqual(MCPAuth("saml"), .unknown("saml"))
    }

    func testOpsSecretsNamesOnlyAndMissing() {
        let s = OpsSecrets(json: JSON.parse("""
        {"configured":true,"site_url":"https://app.infisical.com","project_id":"p","environment":"prod",
         "required":[{"name":"BORDO_INTERNAL_TOKEN","path":"/shared","present":true},{"name":"BORDO_CONSOLE_PASSWORD","path":"/console","present":false}],
         "optional":[{"name":"ANTHROPIC_API_KEY","path":"/agent","present":true}]}
        """)!)
        XCTAssertTrue(s.configured); XCTAssertEqual(s.missingRequired.map(\.name), ["BORDO_CONSOLE_PASSWORD"])
        XCTAssertEqual(s.infisicalURL?.host, "app.infisical.com")
        XCTAssertNil(OpsSecrets(json: ["site_url": "javascript:x"]).infisicalURL)
        let empty = OpsSecrets(json: [:])
        XCTAssertFalse(empty.configured); XCTAssertTrue(empty.required.isEmpty); XCTAssertNil(empty.error)
        XCTAssertEqual(OpsSecrets(json: ["error": "login failed"]).error, "login failed")
    }

    func testOpsStatusAndRestartability() {
        let s = OpsStatus(json: JSON.parse(#"{"supervisor":true,"services":[{"name":"bordod","state":"running","uptime_seconds":12.0}],"restartable":["bordod","bordo-agent"]}"#)!)
        XCTAssertTrue(s.canRestart("bordod")); XCTAssertFalse(s.canRestart("sandbox")); XCTAssertEqual(s.services[0].uptimeSeconds, 12)
        XCTAssertFalse(OpsStatus(json: JSON.parse(#"{"supervisor":false,"restartable":["bordod"]}"#)!).canRestart("bordod"), "no supervisor, no restart")
        XCTAssertFalse(OpsStatus(json: .null).supervisor)
    }

    func testOAuthStartParsing() {
        let o = OAuthStart(json: JSON.parse(#"{"authorization_url":"https://a.example/authorize?x=1","state":"s","expires_in":600}"#)!)
        XCTAssertEqual(o.authorizationURL?.host, "a.example"); XCTAssertEqual(o.state, "s")
    }
}

// MARK: - OAuth callback

final class OAuthCallbackTests: XCTestCase {
    func testCodeAndState() {
        let cb = OAuthCallback.parse(URL(string: "bordo://oauth/callback?code=abc%20d&state=xyz")!)
        XCTAssertEqual(cb, OAuthCallback(code: "abc d", state: "xyz", error: nil, errorDescription: nil))
    }

    func testProviderError() {
        let cb = OAuthCallback.parse(URL(string: "bordo://oauth/callback?error=access_denied&error_description=User%20said%20no&state=s")!)
        XCTAssertEqual(cb?.error, "access_denied"); XCTAssertEqual(cb?.errorDescription, "User said no"); XCTAssertNil(cb?.code)
    }

    func testNothingUsable() {
        XCTAssertNil(OAuthCallback.parse(URL(string: "bordo://oauth/callback")!))
        XCTAssertNil(OAuthCallback.parse(URL(string: "bordo://oauth/callback?state=only")!), "a state alone is not an answer")
        XCTAssertNil(OAuthCallback.parse(URL(string: "bordo://oauth/callback?code=&state=s")!), "an empty code is not a code")
    }
}

// MARK: - Device flow

@MainActor
final class GitHubFlowTests: XCTestCase {
    override func setUp() async throws { GitHubConnectModel.pending = nil }
    override func tearDown() async throws { GitHubConnectModel.pending = nil }

    func testPendingThenConnected() async {
        let api = FakeConnectAPI()
        var statuses: [DeviceStatus] = [DeviceStatus(kind: .pending), DeviceStatus(kind: .pending), DeviceStatus(kind: .connected, login: "octocat")]
        api.deviceStatusFn = { statuses.isEmpty ? DeviceStatus(kind: .connected, login: "octocat") : statuses.removeFirst() }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        await m.load()
        XCTAssertEqual(m.phase, .idle); XCTAssertTrue(m.deviceReady)
        await m.begin()
        guard case .waiting(let start) = m.phase else { return XCTFail("\(m.phase)") }
        XCTAssertEqual(start.userCode, "ABCD-1234")
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        await m.runPolling()
        XCTAssertEqual(m.phase, .connected(login: "octocat", warning: nil))
        XCTAssertNil(GitHubConnectModel.pending, "a finished flow is forgotten")
        XCTAssertEqual(api.calls.filter { $0 == "deviceStatus" }.count, 3)
    }

    func testEndStatesReturnToIdleWithAMessage() async {
        for (kind, text) in [(DeviceStatus.Kind.expired, "expired"), (.denied, "denied"), (.error, "failed"), (.idle, "did not complete")] {
            let api = FakeConnectAPI()
            api.deviceStatusFn = { DeviceStatus(kind: kind) }
            let m = GitHubConnectModel(api: api, sleep: noSleep)
            await m.begin()
            let done = await m.pollOnce()
            XCTAssertTrue(done); XCTAssertEqual(m.phase, .idle)
            XCTAssertTrue(m.error?.contains(text) == true, "\(kind): \(m.error ?? "nil")")
        }
    }

    func testTransientErrorsAreIgnored() async {
        let api = FakeConnectAPI()
        var n = 0
        api.deviceStatusFn = { n += 1; if n <= 3 { throw FakeConnectAPI.Boom() }; return DeviceStatus(kind: .pending) }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        await m.begin()
        for _ in 0..<3 { let done = await m.pollOnce(); XCTAssertFalse(done) }
        XCTAssertEqual(m.transientFailures, 3)
        guard case .waiting = m.phase else { return XCTFail("a dropped tunnel must not end the flow: \(m.phase)") }
        XCTAssertNil(m.error)
        _ = await m.pollOnce()
        XCTAssertEqual(m.transientFailures, 0, "a good answer resets the count")
    }

    func testLocalDeadlineEndsAFlowTheServerForgot() async {
        let api = FakeConnectAPI()
        var clock = Date(timeIntervalSince1970: 1_000)
        let m = GitHubConnectModel(api: api, sleep: noSleep, now: { clock })
        await m.begin()
        clock = clock.addingTimeInterval(900 + 31)
        let done = await m.pollOnce()
        XCTAssertTrue(done); XCTAssertEqual(m.phase, .idle); XCTAssertTrue(m.error?.contains("expired") == true)
        XCTAssertEqual(api.calls.filter { $0 == "deviceStatus" }.count, 0, "no request after the deadline")
    }

    func testPollingStopsWhenTheTaskIsCancelled() async {
        let api = FakeConnectAPI()
        let m = GitHubConnectModel(api: api, sleep: { _ in try? await Task.sleep(for: .seconds(30)) })
        await m.begin()
        let t = Task { await m.runPolling() }
        try? await Task.sleep(for: .milliseconds(50))
        t.cancel()
        await t.value // returns promptly instead of waiting 30 s
        XCTAssertEqual(api.calls.filter { $0 == "deviceStatus" }.count, 0)
    }

    func testRebuiltScreenResumesAFlowInProgress() async {
        let api = FakeConnectAPI()
        let first = GitHubConnectModel(api: api, sleep: noSleep)
        await first.begin()
        // the app went to github.com, the tunnel was rebuilt, the screen was recreated
        let second = GitHubConnectModel(api: api, sleep: noSleep)
        await second.load()
        guard case .waiting(let s) = second.phase else { return XCTFail("\(second.phase)") }
        XCTAssertEqual(s.userCode, "ABCD-1234")
    }

    func testStartFailureShowsTheServersMessage() async {
        let api = FakeConnectAPI()
        api.deviceStartFn = { throw AgentError(status: 412, message: "no GitHub OAuth App client id configured") }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        await m.begin()
        XCTAssertEqual(m.phase, .idle); XCTAssertEqual(m.error, "no GitHub OAuth App client id configured")
    }

    func testTokenIsClearedBeforeItIsSentAndNotKept() async {
        let api = FakeConnectAPI()
        var seen: String?
        var fieldWhenSent: String?
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        api.saveTokenFn = { t in seen = t; fieldWhenSent = DispatchQueue.main.sync { MainActor.assumeIsolated { m.token } }; return ("octocat", nil) }
        m.token = "  ghp_secret  "
        await m.saveToken()
        XCTAssertEqual(seen, "ghp_secret", "trimmed")
        XCTAssertEqual(fieldWhenSent, "", "the field is emptied before the request leaves")
        XCTAssertEqual(m.token, "")
        XCTAssertEqual(m.phase, .connected(login: "octocat", warning: nil))
    }

    func testFailedTokenSaveStillLeavesTheFieldEmpty() async {
        let api = FakeConnectAPI()
        api.saveTokenFn = { _ in throw AgentError(status: 400, message: "token rejected") }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        m.token = "ghp_bad"
        await m.saveToken()
        XCTAssertEqual(m.token, ""); XCTAssertEqual(m.error, "token rejected")
    }

    func testSavedTokenGitHubNoLongerAcceptsShowsAWarning() async {
        let api = FakeConnectAPI()
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat", tokenValid: false) }
        let m = GitHubConnectModel(api: api, sleep: noSleep)
        await m.load()
        guard case .connected(_, let w) = m.phase else { return XCTFail("\(m.phase)") }
        XCTAssertNotNil(w)
    }
}

// MARK: - MCP servers

@MainActor
final class MCPModelTests: XCTestCase {
    func model(_ api: FakeConnectAPI, browser: @escaping (URL, String) async throws -> URL = { _, _ in URL(string: "bordo://oauth/callback?code=c&state=st-1")! }) -> MCPListModel {
        MCPListModel(api: api, authenticate: browser)
    }

    func testDraftValidation() {
        var d = MCPDraft(name: "github", url: "https://api.example.com/mcp")
        XCTAssertTrue(d.isValid, "\(d.problems)")
        for bad in ["", "GitHub", "has space", "a.b", String(repeating: "a", count: 33)] { d.name = bad; XCTAssertFalse(d.isValid, "name \(bad)") }
        d.name = "ok_name-1"; XCTAssertTrue(d.isValid)
        for bad in ["", "ftp://x.com", "http://example.com", "https://", "not a url", "https://user:pw@example.com", "javascript:alert(1)"] {
            d.url = bad; XCTAssertFalse(d.isValid, "url \(bad)")
        }
        for good in ["https://x.com/mcp", "http://localhost:8080/mcp", "http://127.0.0.1/mcp"] { d.url = good; XCTAssertTrue(d.isValid, good) }
        d.url = "https://x.com"
        d.bearerToken = "t"; d.headerName = "X-Key"; d.headerValue = "v"; XCTAssertFalse(d.isValid, "token and header together")
        d.bearerToken = ""; d.headerName = "bad name"; XCTAssertFalse(d.isValid)
        d.headerName = "X-Key"; d.headerValue = ""; XCTAssertFalse(d.isValid, "empty header value")
        d.headerValue = "v"; XCTAssertTrue(d.isValid)
        d.clientSecret = "s"; XCTAssertFalse(d.isValid, "secret without client id"); d.clientID = "id"; XCTAssertTrue(d.isValid)
    }

    func testDraftBody() {
        var d = MCPDraft(name: "github", url: " https://api.example.com/mcp ")
        d.bearerToken = "tok"; d.autoApprove = false
        XCTAssertEqual(d.body["name"].str, "github"); XCTAssertEqual(d.body["url"].str, "https://api.example.com/mcp")
        XCTAssertEqual(d.body["headers"]["Authorization"].str, "Bearer tok"); XCTAssertEqual(d.body["auto_approve"].bool, false)
        XCTAssertTrue(d.body["oauth"].isNull)
        d.bearerToken = ""; d.clientID = "cid"; d.clientSecret = "sec"
        XCTAssertEqual(d.body["oauth"]["client_id"].str, "cid"); XCTAssertEqual(d.body["oauth"]["client_secret"].str, "sec")
        XCTAssertTrue(d.body["headers"].isNull)
        XCTAssertEqual(MCPDraft().autoApprove, false, "auto-approve is off by default")
    }

    func testAddClearsEveryCredentialOnSuccess() async {
        let api = FakeConnectAPI()
        var sent: JSON?
        api.addFn = { sent = $0; return MCPServer(json: ["name": "github", "source": "app", "state": "needs_auth"]) }
        let m = model(api)
        m.draft = MCPDraft(name: "github", url: "https://api.example.com/mcp", bearerToken: "tok", headerName: "", headerValue: "hv", clientID: "cid", clientSecret: "sec")
        m.draft.headerValue = "" // only one credential style is sent; the rest must clear too
        let ok = await m.add()
        XCTAssertTrue(ok)
        XCTAssertEqual(sent?["headers"]["Authorization"].str, "Bearer tok")
        XCTAssertEqual(m.draft, MCPDraft(), "the whole form resets")
        XCTAssertEqual(m.servers.map(\.name), ["github"]); XCTAssertTrue(m.notice?.contains("Sign in") == true)
    }

    func testAddClearsCredentialsEvenWhenTheServerRefuses() async {
        let api = FakeConnectAPI()
        api.addFn = { _ in throw AgentError(status: 400, message: "name already used") }
        let m = model(api)
        m.draft = MCPDraft(name: "github", url: "https://x.com/mcp", bearerToken: "tok", clientID: "cid", clientSecret: "sec")
        let ok = await m.add()
        XCTAssertFalse(ok); XCTAssertEqual(m.error, "name already used")
        XCTAssertEqual(m.draft.bearerToken, ""); XCTAssertEqual(m.draft.clientSecret, ""); XCTAssertEqual(m.draft.headerValue, "")
        XCTAssertEqual(m.draft.name, "github", "the non-secret fields stay so the person can fix the name")
    }

    func testInvalidDraftSendsNothing() async {
        let api = FakeConnectAPI()
        let m = model(api)
        m.draft = MCPDraft(name: "Bad Name", url: "http://example.com", bearerToken: "tok")
        let ok = await m.add()
        XCTAssertFalse(ok); XCTAssertTrue(api.calls.isEmpty)
        XCTAssertEqual(m.draft.bearerToken, "tok", "nothing was sent, so nothing was cleared")
    }

    func testDeleteOnlyAppServers() async {
        let api = FakeConnectAPI()
        let mine = MCPServer(json: ["name": "mine", "source": "app"]), theirs = MCPServer(json: ["name": "theirs", "source": "file"])
        api.serversFn = { [mine, theirs] }
        let m = model(api)
        await m.load()
        await m.delete(theirs)
        XCTAssertFalse(api.calls.contains("delete:theirs")); XCTAssertEqual(m.servers.count, 2)
        await m.delete(mine)
        XCTAssertTrue(api.calls.contains("delete:mine")); XCTAssertEqual(m.servers.map(\.name), ["theirs"])
    }

    func testSignInHappyPath() async {
        let api = FakeConnectAPI()
        var opened: (URL, String)?
        var completed: (String, String?, String?)?
        api.oauthCompleteFn = { s, c, e, _ in completed = (s, c, e); return MCPServer(json: ["name": "google", "state": "connected", "tools": 7, "source": "app"]) }
        let m = model(api, browser: { u, s in opened = (u, s); return URL(string: "bordo://oauth/callback?code=the-code&state=st-1")! })
        await m.signIn(MCPServer(json: ["name": "google", "state": "needs_auth", "source": "app"]))
        XCTAssertEqual(opened?.0.host, "auth.example.com"); XCTAssertEqual(opened?.1, "bordo")
        XCTAssertEqual(completed?.0, "st-1"); XCTAssertEqual(completed?.1, "the-code"); XCTAssertNil(completed?.2)
        XCTAssertNil(m.error); XCTAssertEqual(m.servers.first?.tools, 7)
        XCTAssertEqual(api.calls.first, "oauthStart:google")
    }

    func testSignInSendsTheRedirectTheAppListensOn() async {
        let api = FakeConnectAPI()
        var redirect: String?
        api.oauthStartFn = { _, r in redirect = r; return OAuthStart(json: ["authorization_url": "https://a.example/x", "state": "st-1"]) }
        let m = model(api)
        await m.signIn(MCPServer(json: ["name": "g"]))
        XCTAssertEqual(redirect, "bordo://oauth/callback")
    }

    func testSignInCancelledByThePersonIsNotAnError() async {
        let api = FakeConnectAPI()
        let m = model(api, browser: { _, _ in throw OAuthCancelled() })
        await m.signIn(MCPServer(json: ["name": "google"]))
        XCTAssertNil(m.error); XCTAssertFalse(api.calls.contains("oauthComplete"))
    }

    func testSignInRejectsAStateThatDoesNotMatch() async {
        let api = FakeConnectAPI()
        let m = model(api, browser: { _, _ in URL(string: "bordo://oauth/callback?code=c&state=someone-elses")! })
        await m.signIn(MCPServer(json: ["name": "google"]))
        XCTAssertNotNil(m.error); XCTAssertFalse(api.calls.contains("oauthComplete"), "a mismatched answer is never forwarded")
    }

    func testSignInForwardsAProviderError() async {
        let api = FakeConnectAPI()
        var got: (String?, String?)?
        api.oauthCompleteFn = { _, c, e, d in got = (e, d); throw AgentError(status: 400, message: "sign-in was denied") }
        let m = model(api, browser: { _, _ in URL(string: "bordo://oauth/callback?error=access_denied&error_description=nope&state=st-1")! })
        await m.signIn(MCPServer(json: ["name": "google"]))
        XCTAssertEqual(got?.0, "access_denied"); XCTAssertEqual(got?.1, "nope"); XCTAssertEqual(m.error, "sign-in was denied")
    }

    func testSignInRefusesANonHTTPSAuthorizationURL() async {
        let api = FakeConnectAPI()
        api.oauthStartFn = { _, _ in OAuthStart(json: ["authorization_url": "http://evil.example/authorize", "state": "st-1"]) }
        var opened = false
        let m = model(api, browser: { u, _ in opened = true; return u })
        await m.signIn(MCPServer(json: ["name": "google"]))
        XCTAssertFalse(opened); XCTAssertNotNil(m.error)
    }

    func testReconnectReplacesTheRow() async {
        let api = FakeConnectAPI()
        api.serversFn = { [MCPServer(json: ["name": "g", "state": "failed", "error": "x"])] }
        api.reconnectFn = { _ in MCPServer(json: ["name": "g", "state": "connected", "tools": 3]) }
        let m = model(api)
        await m.load()
        await m.reconnect(m.servers[0])
        XCTAssertEqual(m.servers[0].state, .connected)
    }
}

// MARK: - Secrets and services

@MainActor
final class ServicesModelTests: XCTestCase {
    func supervisorStatus(_ state: String = "running") -> OpsStatus {
        OpsStatus(json: ["supervisor": true, "services": [["name": "bordod", "state": .string(state)], ["name": "bordo-agent", "state": .string(state)]],
                         "restartable": ["bordod", "bordo-agent"]])
    }

    func testRestartWaitsForTheServiceThenReloads() async {
        let api = FakeConnectAPI()
        api.statusFn = { self.supervisorStatus() }
        let m = ServicesModel(api: api, sleep: noSleep)
        await m.load()
        await m.restart("bordod")
        XCTAssertTrue(api.calls.contains("restart:bordod"))
        XCTAssertTrue(m.restarting.isEmpty); XCTAssertEqual(m.notice, "bordod is back.")
    }

    func testAgentRestartToleratesTheOutageAndReconnects() async {
        let api = FakeConnectAPI()
        var statusCalls = 0
        api.statusFn = {
            statusCalls += 1
            if statusCalls == 1 { return self.supervisorStatus() } // initial load
            if statusCalls <= 4 { throw AgentError(status: 0, message: "Can't reach the agent through the tunnel.") } // the outage
            return self.supervisorStatus()
        }
        var reconnected = false
        let m = ServicesModel(api: api, sleep: noSleep, afterAgentRestart: { reconnected = true })
        await m.load()
        await m.restart("bordo-agent")
        XCTAssertTrue(reconnected, "the app is told to re-check its tunnel")
        XCTAssertTrue(m.restarting.isEmpty); XCTAssertNil(m.error)
        XCTAssertEqual(m.notice, "bordo-agent is back.")
    }

    func testNoSupervisorNoRestart() async {
        let api = FakeConnectAPI()
        api.statusFn = { OpsStatus(json: ["supervisor": false, "restartable": ["bordod"]]) }
        let m = ServicesModel(api: api, sleep: noSleep)
        await m.load()
        await m.restart("bordod")
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("restart:") })
    }

    func testRestartRefusedByTheAgentShowsTheError() async {
        let api = FakeConnectAPI()
        api.statusFn = { self.supervisorStatus() }
        api.restartFn = { _ in throw AgentError(status: 409, message: "supervisor unavailable") }
        let m = ServicesModel(api: api, sleep: noSleep)
        await m.load()
        await m.restart("bordod")
        XCTAssertEqual(m.error, "supervisor unavailable"); XCTAssertTrue(m.restarting.isEmpty)
    }

    func testGivesUpWaitingAndSaysSo() async {
        let api = FakeConnectAPI()
        var n = 0
        api.statusFn = { n += 1; if n == 1 { return self.supervisorStatus() }; return self.supervisorStatus("exited") }
        let m = ServicesModel(api: api, sleep: noSleep, maxWaitSeconds: 10)
        await m.load()
        await m.restart("bordod")
        XCTAssertTrue(m.notice?.contains("did not report back") == true)
    }

    func testLoadKeepsWhatItHasWhenARefreshFails() async {
        let api = FakeConnectAPI()
        api.secretsFn = { OpsSecrets(json: ["configured": true]) }
        api.statusFn = { self.supervisorStatus() }
        let m = ServicesModel(api: api, sleep: noSleep)
        await m.load()
        api.secretsFn = { throw FakeConnectAPI.Boom() }; api.statusFn = { throw FakeConnectAPI.Boom() }
        await m.load()
        XCTAssertNotNil(m.secrets); XCTAssertNotNil(m.status); XCTAssertNil(m.error)
    }
}

// MARK: - Screenshot (opt-in)

final class ConnectSnapshotTests: XCTestCase {
    /// Writes a rendering of the Connect screen, with fake data, to $BORDO_SNAPSHOT_CONNECT. No-op otherwise.
    @MainActor func testRenderConnectScreen() async throws {
        guard let path = ProcessInfo.processInfo.environment["BORDO_SNAPSHOT_CONNECT"] else { throw XCTSkip("no BORDO_SNAPSHOT_CONNECT") }
        GitHubConnectModel.pending = nil
        let api = FakeConnectAPI()
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        api.serversFn = {
            [MCPServer(json: ["name": "github", "url": "https://api.githubcopilot.com/mcp/", "source": "app", "state": "connected", "tools": 41, "auth": "github"]),
             MCPServer(json: ["name": "google", "url": "https://mcp.example.com/workspace", "source": "app", "state": "needs_auth", "auth": "oauth"]),
             MCPServer(json: ["name": "notes", "url": "http://localhost:9000/mcp", "source": "file", "state": "failed", "error": "connection refused"])]
        }
        api.secretsFn = {
            OpsSecrets(json: ["configured": true, "site_url": "https://app.infisical.com", "required": [["name": "BORDO_INTERNAL_TOKEN", "path": "/shared", "present": true]],
                              "optional": [["name": "ANTHROPIC_API_KEY", "path": "/agent", "present": true]]])
        }
        api.statusFn = { OpsStatus(json: ["supervisor": false, "services": [["name": "bordod", "state": "running"], ["name": "bordo-agent", "state": "running"]], "restartable": []]) }
        let host = UIHostingController(rootView: NavigationStack { ConnectView(api: api) })
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first, "no window scene in the test host")
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 1500)
        window.rootViewController = host
        window.isHidden = false
        window.makeKeyAndVisible()
        try await Task.sleep(for: .seconds(2)) // let the screens load their fake data
        host.view.frame = window.bounds
        host.view.layoutIfNeeded()
        let img = UIGraphicsImageRenderer(bounds: window.bounds).image { ctx in
            _ = host.view.drawHierarchy(in: window.bounds, afterScreenUpdates: true)
        }
        try XCTUnwrap(img.pngData()).write(to: URL(fileURLWithPath: path))
    }
}

final class LocalSecretsStatusTests: XCTestCase {
    func testLocalBackendIsReportedAsConfiguredLocal() {
        let s = OpsSecrets(json: JSON.parse(#"{"backend":"local","configured":true,"checked":true,"required":[{"name":"BORDO_AGENT_TOKEN","path":"/shared","present":true}],"optional":[]}"#)!)
        XCTAssertTrue(s.isLocal); XCTAssertTrue(s.configured); XCTAssertTrue(s.missingRequired.isEmpty)
    }

    func testAnOlderAgentWithoutTheFieldIsNotLocal() {
        let s = OpsSecrets(json: JSON.parse(#"{"configured":false}"#)!)
        XCTAssertFalse(s.isLocal); XCTAssertEqual(s.backend, "")
    }
}

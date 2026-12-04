import XCTest
import SwiftUI
@testable import Bordo

// Tests for the MCP catalog: parsing, grouping and search, row state, and the one-tap flows.
// Uses FakeConnectAPI from ConnectTests.swift: no network, no browser.

private func entry(_ id: String, name: String? = nil, auth: String = "oauth", category: String = "Productivity",
                   installed: Bool = false, state: String? = nil, token: Bool = false, desc: String = "") -> CatalogEntry {
    var o: [String: JSON] = ["id": .string(id), "name": .string(name ?? id.capitalized), "description": .string(desc),
                             "category": .string(category), "auth": .string(auth),
                             "url": .string("https://mcp.example.com/\(id)"), "installed": .bool(installed)]
    if let state { o["state"] = .string(state) }
    if token {
        o["token"] = ["label": "GitHub token (classic)", "placeholder": "ghp_…",
                      "create_url": "https://github.com/settings/tokens/new?scopes=repo", "help": "Create one with repo."]
    }
    return CatalogEntry(json: .object(o))!
}

private func server(_ name: String, state: String = "connected", tools: Int = 0, error: String = "", auth: String = "oauth") -> MCPServer {
    MCPServer(json: ["name": .string(name), "url": .string("https://mcp.example.com/\(name)"), "source": "app",
                     "state": .string(state), "tools": .number(Double(tools)), "error": .string(error), "auth": .string(auth)])
}

private let callbackOK = URL(string: "bordo://oauth/callback?code=the-code&state=st-1")!

// MARK: - Parsing

final class CatalogParsingTests: XCTestCase {
    func testFullResponse() throws {
        let j = try XCTUnwrap(JSON.parse(#"""
        {"entries":[
          {"id":"github","name":"GitHub","description":"Repos and issues","category":"Code & DevOps","auth":"token","url":"https://api.githubcopilot.com/mcp/",
           "token":{"header":"Authorization","prefix":"Bearer ","label":"GitHub token (classic)","placeholder":"ghp_…","create_url":"https://github.com/settings/tokens/new?scopes=repo","help":"Create one."},
           "installed":false},
          {"id":"notion","name":"Notion","description":"Pages","category":"Productivity","auth":"oauth","url":"https://mcp.notion.com/mcp","installed":true,"state":"needs_auth"},
          {"id":"context7","name":"Context7","category":"Code & DevOps","auth":"none","url":"https://mcp.context7.com/mcp","installed":true,"state":"connected"}]}
        """#))
        let es = j["entries"].array.compactMap(CatalogEntry.init(json:))
        XCTAssertEqual(es.map(\.id), ["github", "notion", "context7"])
        XCTAssertEqual(es[0].auth, .token); XCTAssertEqual(es[1].auth, .oauth); XCTAssertEqual(es[2].auth, .none)
        XCTAssertEqual(es[0].token?.label, "GitHub token (classic)"); XCTAssertEqual(es[0].token?.placeholder, "ghp_…")
        XCTAssertEqual(es[0].token?.createLink?.host, "github.com")
        XCTAssertNil(es[1].token)
        XCTAssertTrue(es[1].installed); XCTAssertEqual(es[1].state, .needsAuth)
        XCTAssertEqual(es[2].description, "", "a missing description is empty, not a crash")
        XCTAssertTrue(es.allSatisfy(\.isSupported))
    }

    func testUnknownAuthIsKeptAndUnsupported() {
        let e = CatalogEntry(json: ["id": "x", "name": "X", "auth": "saml", "url": "https://x.example.com"])!
        XCTAssertEqual(e.auth, .unknown("saml")); XCTAssertFalse(e.isSupported)
    }

    func testMissingFieldsDegrade() {
        let e = CatalogEntry(json: ["id": "bare"])!
        XCTAssertEqual(e.name, "bare", "the name falls back to the id")
        XCTAssertEqual(e.category, CatalogEntry.otherCategory)
        XCTAssertEqual(e.description, ""); XCTAssertEqual(e.url, "")
        XCTAssertFalse(e.installed); XCTAssertNil(e.state); XCTAssertNil(e.token)
        XCTAssertEqual(e.auth, .unknown(""), "no auth kind is not something this app can connect")
        XCTAssertFalse(e.isSupported)
    }

    func testEntriesWithoutAnIdAreDropped() {
        XCTAssertNil(CatalogEntry(json: ["name": "No id", "auth": "oauth"]))
        XCTAssertNil(CatalogEntry(json: ["id": ""]))
        XCTAssertNil(CatalogEntry(json: .null))
    }

    func testAnUnreadableResponseYieldsNoEntries() {
        XCTAssertEqual(JSON.parse(#"{"entries":"nope"}"#)!["entries"].array.compactMap(CatalogEntry.init(json:)).count, 0)
        XCTAssertEqual(JSON.null["entries"].array.compactMap(CatalogEntry.init(json:)).count, 0)
    }

    func testTokenLinkIsHTTPSOnly() {
        func link(_ u: String) -> URL? { CatalogToken(json: ["create_url": .string(u)]).createLink }
        XCTAssertEqual(link("https://github.com/settings/tokens/new")?.host, "github.com")
        for bad in ["http://github.com/x", "javascript:alert(1)", "bordo://x", "file:///etc/passwd", "", "not a url", "https://"] {
            XCTAssertNil(link(bad), bad)
        }
    }

    func testTokenSpecDefaults() {
        let t = CatalogToken(json: [:])
        XCTAssertEqual(t.label, "Access token"); XCTAssertEqual(t.placeholder, "Token"); XCTAssertNil(t.createLink)
        XCTAssertEqual(CatalogToken.fallback, t)
    }

    func testMonogramAndStableHue() {
        XCTAssertEqual(entry("notion").monogram, "N")
        XCTAssertEqual(entry("m", name: "monday.com").monogram, "M")
        XCTAssertEqual(entry("f", name: "🙂 Foo").monogram, "F", "skips a leading emoji")
        XCTAssertEqual(entry("x1", name: "!!!").monogram, "X", "falls back to the id")
        XCTAssertEqual(CatalogEntry(json: ["id": "__", "name": "--"])!.monogram, "•")
        // The colour must not change between launches: pinned values from FNV-1a, not Swift's random hashing.
        XCTAssertEqual(stableHue("notion"), 60.0 / 360.0, accuracy: 1e-12)
        XCTAssertEqual(stableHue("github"), 306.0 / 360.0, accuracy: 1e-12)
        XCTAssertEqual(stableHue("linear"), 288.0 / 360.0, accuracy: 1e-12)
        XCTAssertEqual(entry("notion").hue, stableHue("notion"))
        for id in ["a", "b", "notion", "🙂", ""] { XCTAssertTrue((0..<1).contains(stableHue(id)), id) }
    }
}

// MARK: - Grouping and search

final class CatalogGroupingTests: XCTestCase {
    let all = [
        entry("stripe", name: "Stripe", category: "Business"),
        entry("zed", name: "zeta tool", category: "Zeta"),
        entry("sentry", name: "Sentry", category: "Code & DevOps", desc: "Investigate errors"),
        entry("notion", name: "Notion", category: "Productivity", desc: "Pages and databases"),
        entry("atlas", name: "Atlas", category: "Code & DevOps"),
        entry("alpha", name: "alpha tool", category: "Alpha"),
        entry("linear", name: "Linear", category: "Productivity"),
    ]

    func testFixedCategoryOrderThenAlphabeticalOthers() {
        XCTAssertEqual(CatalogEntry.grouped(all).map(\.category), ["Code & DevOps", "Productivity", "Business", "Alpha", "Zeta"])
    }

    func testEntriesSortedByNameWhateverTheInputOrder() {
        let g = CatalogEntry.grouped(all)
        XCTAssertEqual(g[0].entries.map(\.name), ["Atlas", "Sentry"])
        XCTAssertEqual(g[1].entries.map(\.name), ["Linear", "Notion"])
        XCTAssertEqual(CatalogEntry.grouped(all.reversed()).map(\.entries).map { $0.map(\.id) }, g.map(\.entries).map { $0.map(\.id) })
    }

    func testSearchMatchesNameDescriptionCategoryAndIdAnyCase() {
        func ids(_ q: String) -> [String] { CatalogEntry.grouped(all, matching: q).flatMap(\.entries).map(\.id) }
        XCTAssertEqual(ids("SENT"), ["sentry"])
        XCTAssertEqual(ids("databases"), ["notion"], "description")
        XCTAssertEqual(ids("busin"), ["stripe"], "category")
        XCTAssertEqual(ids("zed"), ["zed"], "id")
        XCTAssertEqual(ids("  notion  "), ["notion"], "surrounding spaces ignored")
        XCTAssertEqual(ids("nothing like this"), [])
        XCTAssertEqual(ids("").count, all.count)
    }

    func testGroupsWithNoMatchesDisappear() {
        XCTAssertEqual(CatalogEntry.grouped(all, matching: "stripe").map(\.category), ["Business"])
    }
}

// MARK: - Model

@MainActor
final class CatalogModelTests: XCTestCase {
    /// A catalog model over a fake agent whose server list is whatever `world.servers` says.
    final class World { var servers: [MCPServer] = []; var browserURL: URL? = callbackOK; var browserError: Error? }

    func make(_ api: FakeConnectAPI, _ world: World = World()) -> CatalogModel {
        api.serversFn = { world.servers }
        let mcp = MCPListModel(api: api) { _, _ in
            if let e = world.browserError { throw e }
            return world.browserURL ?? callbackOK
        }
        return CatalogModel(api: api, mcp: mcp)
    }

    func testStatusMapping() async {
        let world = World()
        world.servers = [server("notion", tools: 5), server("linear", state: "needs_auth"),
                         server("sentry", state: "failed", error: "connection refused"), server("neon", state: "disabled")]
        let api = FakeConnectAPI()
        api.catalogFn = { [entry("notion"), entry("linear"), entry("sentry"), entry("neon"), entry("stripe"),
                           entry("weird", auth: "saml"), entry("vercel", installed: true, state: "connected"),
                           entry("figma", installed: true, state: "needs_auth"), entry("hf", auth: "none", installed: true)] }
        let m = make(api, world)
        await m.load()
        func st(_ id: String) -> CatalogRowStatus { m.status(of: m.entries.first { $0.id == id }!) }
        XCTAssertEqual(st("notion"), .connected(tools: 5))
        XCTAssertEqual(st("linear"), .needsSignIn)
        XCTAssertEqual(st("sentry"), .failed("connection refused"))
        XCTAssertEqual(st("neon"), .added("disabled"))
        XCTAssertEqual(st("stripe"), .available)
        XCTAssertEqual(st("weird"), .unsupported)
        XCTAssertEqual(st("vercel"), .connected(tools: nil), "installed per the catalog, not in the live list")
        XCTAssertEqual(st("figma"), .needsSignIn)
        XCTAssertEqual(st("hf"), .connected(tools: nil), "installed with no state means it is up")
    }

    func testAServerAddedByTheSameAddressCountsAsInstalled() async {
        let world = World()
        world.servers = [MCPServer(json: ["name": "my-notion", "url": "https://mcp.example.com/notion", "source": "file", "state": "connected", "tools": 3])]
        let api = FakeConnectAPI(); api.catalogFn = { [entry("notion")] }
        let m = make(api, world); await m.load()
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 3))
    }

    func testLoadFailureShowsTheMessageAndKeepsWorking() async {
        let api = FakeConnectAPI(); api.catalogFn = { throw AgentError(status: 502, message: "agent unreachable") }
        let m = make(api); await m.load()
        XCTAssertEqual(m.error, "agent unreachable"); XCTAssertTrue(m.loaded); XCTAssertTrue(m.groups.isEmpty)
    }

    // One tap, OAuth: add, then straight into sign-in, then connected.
    func testOAuthEntryConnectsWithOneTap() async {
        let world = World()
        let api = FakeConnectAPI()
        api.catalogFn = { [entry("notion")] }
        api.addCatalogFn = { id, token in
            XCTAssertEqual(id, "notion"); XCTAssertNil(token)
            world.servers = [server("notion", state: "needs_auth")]
            return server("notion", state: "needs_auth")
        }
        api.oauthCompleteFn = { st, code, _, _ in
            XCTAssertEqual(st, "st-1"); XCTAssertEqual(code, "the-code")
            world.servers = [server("notion", tools: 9)]
            return server("notion", tools: 9)
        }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        let c = api.calls
        XCTAssertTrue(c.contains("addCatalog:notion")); XCTAssertTrue(c.contains("oauthStart:notion")); XCTAssertTrue(c.contains("oauthComplete"))
        XCTAssertLessThan(c.firstIndex(of: "addCatalog:notion")!, c.firstIndex(of: "oauthStart:notion")!)
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 9))
        XCTAssertNil(m.error); XCTAssertNil(m.mcp.error); XCTAssertTrue(m.rowErrors.isEmpty)
        XCTAssertGreaterThan(c.lastIndex(of: "servers")!, c.firstIndex(of: "oauthComplete")!, "the list is refreshed after the change")
        XCTAssertGreaterThan(c.lastIndex(of: "catalog")!, c.firstIndex(of: "oauthComplete")!, "so is the catalog")
    }

    func testSignInUsesTheAppsRedirect() async {
        let world = World(); let api = FakeConnectAPI()
        var redirect: String?
        api.oauthStartFn = { _, r in redirect = r; return OAuthStart(json: ["authorization_url": "https://auth.example.com/a", "state": "st-1", "expires_in": 600]) }
        api.catalogFn = { [entry("notion")] }
        api.addCatalogFn = { _, _ in world.servers = [server("notion", state: "needs_auth")]; return server("notion", state: "needs_auth") }
        let m = make(api, world); await m.load(); await m.tap(m.entries[0])
        XCTAssertEqual(redirect, "bordo://oauth/callback")
    }

    func testCancelledSignInIsNotAnErrorAndTheRowOffersSignIn() async {
        let world = World(); world.browserError = OAuthCancelled()
        let api = FakeConnectAPI()
        api.catalogFn = { [entry("notion")] }
        api.addCatalogFn = { _, _ in world.servers = [server("notion", state: "needs_auth")]; return server("notion", state: "needs_auth") }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        XCTAssertNil(m.error); XCTAssertNil(m.mcp.error); XCTAssertNil(m.rowErrors["notion"])
        XCTAssertEqual(m.status(of: m.entries[0]), .needsSignIn)
        XCTAssertFalse(api.calls.contains("oauthComplete"))
    }

    func testFailedSignInKeepsTheServerShowsWhyAndCanRetry() async {
        let world = World(); world.browserError = AgentError(status: 0, message: "The provider refused the sign-in.")
        let api = FakeConnectAPI()
        api.catalogFn = { [entry("notion")] }
        api.addCatalogFn = { _, _ in world.servers = [server("notion", state: "needs_auth")]; return server("notion", state: "needs_auth") }
        api.oauthCompleteFn = { _, _, _, _ in world.servers = [server("notion", tools: 4)]; return server("notion", tools: 4) }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        XCTAssertEqual(m.status(of: m.entries[0]), .failed("The provider refused the sign-in."))
        XCTAssertEqual(m.mcp.servers.map(\.name), ["notion"], "the server stays in the list")
        // Retry: the row is tappable again and finishes the sign-in without adding a second time.
        world.browserError = nil
        let addsBefore = api.calls.filter { $0 == "addCatalog:notion" }.count
        await m.tap(m.entries[0])
        XCTAssertEqual(api.calls.filter { $0 == "addCatalog:notion" }.count, addsBefore, "no second add")
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 4))
        XCTAssertNil(m.rowErrors["notion"])
    }

    func testEntryWithoutSignInDoesNotStartOne() async {
        let api = FakeConnectAPI()
        let world = World()
        api.catalogFn = { [entry("context7", auth: "none")] }
        api.addCatalogFn = { _, _ in world.servers = [server("context7", tools: 2, auth: "none")]; return server("context7", tools: 2, auth: "none") }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        XCTAssertTrue(api.calls.contains("addCatalog:context7"))
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("oauth") })
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 2))
    }

    // Token entries ask first.
    func testTokenEntryOpensTheSheetAndSendsNothing() async {
        let api = FakeConnectAPI(); api.catalogFn = { [entry("github", auth: "token", token: true)] }
        let m = make(api); await m.load()
        await m.tap(m.entries[0])
        XCTAssertEqual(m.tokenEntry?.id, "github")
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("addCatalog") })
    }

    func testTokenIsClearedBeforeItIsSentAndNotKept() async {
        let world = World(); let api = FakeConnectAPI()
        var seen: String?; var fieldWhenSent: String?
        api.catalogFn = { [entry("github", auth: "token", token: true)] }
        let m = make(api, world); await m.load()
        api.addCatalogFn = { id, t in
            seen = t
            fieldWhenSent = DispatchQueue.main.sync { MainActor.assumeIsolated { m.token } }
            world.servers = [server("github", tools: 41, auth: "header")]
            return server("github", tools: 41, auth: "header")
        }
        await m.tap(m.entries[0])
        m.token = "  ghp_secret  "
        let ok = await m.submitToken()
        XCTAssertTrue(ok)
        XCTAssertEqual(seen, "ghp_secret", "trimmed")
        XCTAssertEqual(fieldWhenSent, "", "the field is emptied before the request leaves")
        XCTAssertEqual(m.token, ""); XCTAssertNil(m.tokenEntry, "the sheet closes")
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("oauth") })
    }

    func testFailedTokenAddStillLeavesTheFieldEmptyAndShowsTheMessage() async {
        let api = FakeConnectAPI(); api.catalogFn = { [entry("github", auth: "token", token: true)] }
        api.addCatalogFn = { _, _ in throw AgentError(status: 400, message: "GitHub rejected the token") }
        let m = make(api); await m.load()
        await m.tap(m.entries[0]); m.token = "ghp_bad"
        let ok = await m.submitToken()
        XCTAssertFalse(ok)
        XCTAssertEqual(m.token, ""); XCTAssertEqual(m.tokenError, "GitHub rejected the token")
        XCTAssertNotNil(m.tokenEntry, "the sheet stays open so the person can retype")
    }

    func testEmptyTokenSendsNothingAndCancelClearsEverything() async {
        let api = FakeConnectAPI(); api.catalogFn = { [entry("github", auth: "token", token: true)] }
        let m = make(api); await m.load()
        await m.tap(m.entries[0]); m.token = "   "
        let ok = await m.submitToken()
        XCTAssertFalse(ok); XCTAssertFalse(api.calls.contains { $0.hasPrefix("addCatalog") })
        m.token = "typed"; m.tokenError = "x"
        m.cancelTokenSheet()
        XCTAssertEqual(m.token, ""); XCTAssertNil(m.tokenEntry); XCTAssertNil(m.tokenError)
    }

    func testConflictShowsTheMessageOnTheRowAndDoesNotSignIn() async {
        let api = FakeConnectAPI(); api.catalogFn = { [entry("notion")] }
        api.addCatalogFn = { _, _ in throw AgentError(status: 409, message: "notion is already added") }
        let m = make(api); await m.load()
        await m.tap(m.entries[0])
        XCTAssertEqual(m.rowErrors["notion"], "notion is already added")
        XCTAssertEqual(m.status(of: m.entries[0]), .failed("notion is already added"))
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("oauth") })
    }

    func testNextAttemptClearsTheOldMessage() async {
        let world = World(); let api = FakeConnectAPI(); api.catalogFn = { [entry("notion")] }
        var fail = true
        api.addCatalogFn = { _, _ in
            if fail { throw AgentError(status: 400, message: "temporary") }
            world.servers = [server("notion", tools: 1)]; return server("notion", tools: 1)
        }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0]); XCTAssertEqual(m.rowErrors["notion"], "temporary")
        fail = false
        await m.tap(m.entries[0])
        XCTAssertNil(m.rowErrors["notion"]); XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 1))
    }

    // A tap must never touch a working or unsupported server.
    func testTappingConnectedAddedUnsupportedOrBusyRowsDoesNothing() async {
        let world = World()
        world.servers = [server("notion", tools: 5), server("neon", state: "disabled")]
        let api = FakeConnectAPI()
        api.catalogFn = { [entry("notion"), entry("neon"), entry("weird", auth: "saml")] }
        let m = make(api, world); await m.load()
        let before = api.calls.count
        for e in m.entries { await m.tap(e) }
        XCTAssertEqual(api.calls.count, before, "no request for connected, added or unsupported rows")
        XCTAssertNil(m.tokenEntry)
    }

    func testTappingAnAddedServerThatNeedsSignInSignsInWithoutAdding() async {
        let world = World(); world.servers = [server("linear", state: "needs_auth")]
        let api = FakeConnectAPI(); api.catalogFn = { [entry("linear")] }
        api.oauthCompleteFn = { _, _, _, _ in world.servers = [server("linear", tools: 6)]; return server("linear", tools: 6) }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        XCTAssertFalse(api.calls.contains { $0.hasPrefix("addCatalog") })
        XCTAssertTrue(api.calls.contains("oauthStart:linear"))
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 6))
    }

    func testTappingAFailedServerReconnectsIt() async {
        let world = World(); world.servers = [server("sentry", state: "failed", error: "timeout", auth: "oauth")]
        let api = FakeConnectAPI(); api.catalogFn = { [entry("sentry")] }
        api.reconnectFn = { n in world.servers = [server(n, tools: 3)]; return server(n, tools: 3) }
        let m = make(api, world); await m.load()
        await m.tap(m.entries[0])
        XCTAssertTrue(api.calls.contains("reconnect:sentry")); XCTAssertFalse(api.calls.contains { $0.hasPrefix("addCatalog") })
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 3))
    }

    func testSearchFiltersGroups() async {
        let api = FakeConnectAPI(); api.catalogFn = { [entry("notion", desc: "Pages"), entry("stripe", category: "Business")] }
        let m = make(api); await m.load()
        XCTAssertEqual(m.groups.map(\.category), ["Productivity", "Business"])
        m.search = "strip"
        XCTAssertEqual(m.groups.flatMap(\.entries).map(\.id), ["stripe"])
    }
}

// MARK: - GitHub: reuse Bordo's own login

private let ghNoSleep: Sleeper = { _ in }

private func ghEntry() -> CatalogEntry { entry("github", name: "GitHub", auth: "github", category: "Code & DevOps", token: true) }

final class CatalogGitHubParsingTests: XCTestCase {
    func testGitHubAuthKindIsSupportedAndKeepsItsTokenFallback() {
        let e = ghEntry()
        XCTAssertEqual(e.auth, .github); XCTAssertTrue(e.isSupported)
        XCTAssertEqual(e.token?.placeholder, "ghp_…", "the manual token spec is still there")
        XCTAssertEqual(MCPAuth("github"), .github)
        XCTAssertFalse(CatalogEntry(json: ["id": "x", "auth": "githubby"])!.isSupported, "truly unknown kinds stay unsupported")
    }

    func testConflictCodeIsParsedFromTheAgentAnswer() throws {
        let j = try XCTUnwrap(JSON.parse(#"{"error":"GitHub is not connected to Bordo yet.","code":"github_not_connected"}"#))
        let e = CatalogAddError.from(status: 409, json: j)
        XCTAssertEqual(e.status, 409); XCTAssertEqual(e.message, "GitHub is not connected to Bordo yet.")
        XCTAssertEqual(e.code, "github_not_connected"); XCTAssertTrue(e.isGitHubNotConnected)
        XCTAssertEqual(e.localizedDescription, "GitHub is not connected to Bordo yet.")
    }

    func testOtherConflictsAndMissingFieldsAreNotTheGitHubCase() throws {
        let taken = CatalogAddError.from(status: 409, json: try XCTUnwrap(JSON.parse(#"{"error":"a server with that name already exists"}"#)))
        XCTAssertNil(taken.code); XCTAssertFalse(taken.isGitHubNotConnected)
        XCTAssertFalse(CatalogAddError.from(status: 409, json: try XCTUnwrap(JSON.parse(#"{"error":"x","code":""}"#))).isGitHubNotConnected)
        XCTAssertEqual(CatalogAddError.from(status: 500, json: .null).message, "Request failed (500)")
        XCTAssertEqual(CatalogAddError.from(status: 401, json: .null).message, "The agent rejected the agent token.")
    }
}

@MainActor
final class CatalogGitHubTests: XCTestCase {
    final class World {
        var servers: [MCPServer] = []
        var loggedIn = false
        var deviceStatus: [DeviceStatus] = []   // consumed one per poll; the last one repeats
    }

    override func setUp() async throws {
        GitHubConnectModel.pending = nil
        CatalogModel.pendingGitHubEntry = nil
    }
    override func tearDown() async throws {
        GitHubConnectModel.pending = nil
        CatalogModel.pendingGitHubEntry = nil
    }

    func make(_ api: FakeConnectAPI, _ world: World, deviceReady: Bool = true) -> CatalogModel {
        api.catalogFn = { [ghEntry()] }
        api.serversFn = { world.servers }
        api.githubStatusFn = { GitHubStatus(connected: world.loggedIn, deviceReady: deviceReady, login: world.loggedIn ? "octocat" : nil) }
        api.deviceStatusFn = {
            if world.deviceStatus.count > 1 { return world.deviceStatus.removeFirst() }
            return world.deviceStatus.first ?? DeviceStatus(kind: .pending)
        }
        api.addCatalogFn = { id, token in
            let s = server(id, tools: 41, auth: token == nil ? "github" : "header")
            world.servers = [s]
            return s
        }
        api.deleteFn = { n in world.servers.removeAll { $0.name == n } }
        api.reconnectFn = { n in let s = server(n, tools: 41, auth: "github"); world.servers = [s]; return s }
        let mcp = MCPListModel(api: api) { _, _ in callbackOK }
        return CatalogModel(api: api, mcp: mcp, github: GitHubConnectModel(api: api, sleep: ghNoSleep))
    }

    private func adds(_ api: FakeConnectAPI) -> Int { api.calls.filter { $0 == "addCatalog:github" }.count }

    // Already logged in to GitHub with Bordo: one tap, one add, no browser.
    func testConnectedGitHubIsAddedWithASingleRequest() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true
        let m = make(api, w); await m.load()
        await m.tap(m.entries[0])
        XCTAssertEqual(adds(api), 1)
        XCTAssertFalse(api.calls.contains("deviceStart")); XCTAssertNil(m.githubFlowEntry)
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
        XCTAssertTrue(m.rowErrors.isEmpty); XCTAssertNil(m.tokenEntry)
    }

    // Not logged in: the device flow runs, and the add happens by itself when the person has approved.
    func testNotConnectedRunsTheDeviceFlowThenAddsAutomatically() async {
        let api = FakeConnectAPI(); let w = World()
        let m = make(api, w); await m.load()
        await m.tap(m.entries[0])
        // The sheet is up with the code; nothing was added yet.
        XCTAssertEqual(m.githubFlowEntry?.id, "github")
        if case .waiting(let start) = m.github.phase { XCTAssertEqual(start.userCode, "ABCD-1234") } else { XCTFail("expected a waiting login, got \(m.github.phase)") }
        XCTAssertEqual(adds(api), 0)
        XCTAssertEqual(m.status(of: m.entries[0]), .working, "the row shows progress while the sheet is up")
        XCTAssertEqual(CatalogModel.pendingGitHubEntry, "github")

        // The person approves on github.com: still pending once, then connected.
        w.deviceStatus = [DeviceStatus(kind: .pending), DeviceStatus(kind: .connected, login: "octocat")]
        api.deviceStatusFn = { w.deviceStatus.count > 1 ? w.deviceStatus.removeFirst() : w.deviceStatus[0] }
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        w.loggedIn = true
        await m.driveGitHubFlow()

        XCTAssertEqual(adds(api), 1, "retried automatically, exactly once")
        XCTAssertNil(m.githubFlowEntry); XCTAssertNil(CatalogModel.pendingGitHubEntry); XCTAssertNil(GitHubConnectModel.pending)
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
        XCTAssertTrue(m.rowErrors.isEmpty)
    }

    func testTappingAgainWhileTheLoginIsWaitingDoesNotStartASecondOne() async {
        let api = FakeConnectAPI(); let m = make(api, World()); await m.load()
        await m.tap(m.entries[0]); await m.tap(m.entries[0])
        XCTAssertEqual(api.calls.filter { $0 == "deviceStart" }.count, 1)
    }

    func testPollingToleratesDroppedRequests() async {
        let api = FakeConnectAPI(); let w = World()
        let m = make(api, w); await m.load(); await m.tap(m.entries[0])
        var n = 0
        api.deviceStatusFn = { n += 1; if n <= 3 { throw AgentError(status: 0, message: "Can't reach the agent through the tunnel.") }; return DeviceStatus(kind: .connected, login: "octocat") }
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        await m.driveGitHubFlow()
        XCTAssertEqual(adds(api), 1); XCTAssertTrue(m.rowErrors.isEmpty, "a dropped tunnel is not a failure")
    }

    // This server cannot do the device flow: straight to the token sheet.
    func testDeviceFlowUnavailableGoesStraightToTheTokenSheet() async {
        let api = FakeConnectAPI(); let m = make(api, World(), deviceReady: false); await m.load()
        await m.tap(m.entries[0])
        XCTAssertEqual(m.tokenEntry?.id, "github")
        XCTAssertFalse(api.calls.contains("deviceStart")); XCTAssertEqual(adds(api), 0); XCTAssertNil(m.githubFlowEntry)
        XCTAssertNotEqual(m.status(of: m.entries[0]), .working, "the row is not stuck")
    }

    // The status call fails, so the app tries the add; the agent answers 409 github_not_connected: log in.
    func testNotConnectedAnswerFromTheAgentStartsTheLogin() async {
        let api = FakeConnectAPI(); let w = World(); let m = make(api, w); await m.load()
        var statusCalls = 0
        api.githubStatusFn = { statusCalls += 1; if statusCalls == 1 { throw AgentError(status: 502, message: "agent unreachable") }; return GitHubStatus(connected: false, deviceReady: true) }
        var addTries = 0
        api.addCatalogFn = { id, _ in
            addTries += 1
            if addTries == 1 { throw CatalogAddError(status: 409, message: "GitHub is not connected to Bordo yet.", code: "github_not_connected") }
            let s = server(id, tools: 41, auth: "github"); w.servers = [s]; return s
        }
        await m.tap(m.entries[0])
        XCTAssertEqual(addTries, 1)
        XCTAssertEqual(m.githubFlowEntry?.id, "github", "the login started")
        XCTAssertTrue(api.calls.contains("deviceStart"))

        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        api.deviceStatusFn = { DeviceStatus(kind: .connected, login: "octocat") }
        await m.driveGitHubFlow()
        XCTAssertEqual(addTries, 2, "the add was retried after the login")
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
    }

    func testANameConflictWithoutTheCodeIsJustAMessage() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true; let m = make(api, w); await m.load()
        api.addCatalogFn = { _, _ in throw CatalogAddError(status: 409, message: "a server with that name already exists", code: nil) }
        await m.tap(m.entries[0])
        XCTAssertEqual(m.status(of: m.entries[0]), .failed("a server with that name already exists"))
        XCTAssertFalse(api.calls.contains("deviceStart")); XCTAssertNil(m.githubFlowEntry)
    }

    // GitHub's MCP server did not take the login: offer a personal access token, and make the token path work.
    func testRejectedLoginOffersATokenAndTheTokenReplacesTheServer() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true; let m = make(api, w); await m.load()
        let hint = "GitHub did not accept the connected login. Use a personal access token instead."
        api.addCatalogFn = { id, token in
            if token == nil { let s = server(id, state: "needs_auth", error: hint, auth: "github"); w.servers = [s]; return s }
            let s = server(id, tools: 41, auth: "header"); w.servers = [s]; return s
        }
        await m.tap(m.entries[0])
        XCTAssertEqual(m.status(of: m.entries[0]), .failed(hint))
        XCTAssertTrue(m.offersToken(m.entries[0]), "the row offers a personal access token")
        XCTAssertNil(m.tokenEntry, "but does not open the sheet by itself")

        m.openTokenSheet(m.entries[0])                      // the 'Use a personal access token instead' button
        XCTAssertEqual(m.tokenEntry?.id, "github")
        m.token = "  ghp_secret  "
        let ok = await m.submitToken()
        XCTAssertTrue(ok)
        let c = api.calls
        XCTAssertLessThan(c.firstIndex(of: "delete:github")!, c.lastIndex(of: "addCatalog:github")!, "the stale server is removed before the token add")
        XCTAssertEqual(m.token, ""); XCTAssertNil(m.tokenEntry); XCTAssertEqual(m.github.token, "")
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
        XCTAssertFalse(m.offersToken(m.entries[0]))
    }

    func testTokenIsNotOfferedOnRowsThatAreNotGitHubOrNotBroken() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true; let m = make(api, w); await m.load()
        XCTAssertFalse(m.offersToken(m.entries[0]), "available: just tap")
        await m.tap(m.entries[0])
        XCTAssertFalse(m.offersToken(m.entries[0]), "connected")
        XCTAssertFalse(m.offersToken(entry("notion", state: "failed")), "other servers have no token fallback")
    }

    func testRetryOnABrokenGitHubServerReconnectsItWithoutAddingAgain() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true; let m = make(api, w)
        w.servers = [server("github", state: "needs_auth", error: "token rejected", auth: "github")]
        await m.load()
        await m.tap(m.entries[0])
        XCTAssertTrue(api.calls.contains("reconnect:github")); XCTAssertEqual(adds(api), 0)
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
    }

    // A person who closes the sheet has not made a mistake.
    func testCancellingTheLoginIsNotAnError() async {
        let api = FakeConnectAPI(); let w = World(); let m = make(api, w); await m.load()
        await m.tap(m.entries[0])
        XCTAssertNotNil(m.githubFlowEntry)
        m.dismissGitHubFlow()
        XCTAssertNil(m.githubFlowEntry); XCTAssertNil(CatalogModel.pendingGitHubEntry); XCTAssertNil(GitHubConnectModel.pending)
        XCTAssertEqual(m.github.phase, .idle)
        XCTAssertNil(m.rowErrors["github"]); XCTAssertNil(m.error)
        XCTAssertEqual(m.status(of: m.entries[0]), .available, "back to where it started")
        await m.driveGitHubFlow()                            // the view's task ends after a cancel
        XCTAssertEqual(adds(api), 0)
        // And it can be started again.
        await m.tap(m.entries[0])
        XCTAssertEqual(api.calls.filter { $0 == "deviceStart" }.count, 2)
    }

    func testDeniedOrExpiredLoginShowsTheReasonAndStillOffersAToken() async {
        let api = FakeConnectAPI(); let w = World(); let m = make(api, w); await m.load()
        await m.tap(m.entries[0])
        api.deviceStatusFn = { DeviceStatus(kind: .denied) }
        await m.driveGitHubFlow()
        XCTAssertEqual(m.status(of: m.entries[0]), .failed("GitHub login was denied."))
        XCTAssertTrue(m.offersToken(m.entries[0]))
        XCTAssertNil(m.githubFlowEntry); XCTAssertEqual(adds(api), 0)
    }

    func testStartFailureIsReportedOnTheRow() async {
        let api = FakeConnectAPI(); let w = World(); let m = make(api, w); await m.load()
        api.deviceStartFn = { throw AgentError(status: 502, message: "GitHub is unreachable") }
        await m.tap(m.entries[0])
        XCTAssertEqual(m.status(of: m.entries[0]), .failed("GitHub is unreachable"))
        XCTAssertNil(m.githubFlowEntry)
    }

    // The app went to github.com and came back: the screen was rebuilt, but the login carries on.
    func testRebuiltScreenResumesTheLoginInProgress() async {
        let api = FakeConnectAPI(); let w = World()
        let first = make(api, w); await first.load(); await first.tap(first.entries[0])
        XCTAssertNotNil(GitHubConnectModel.pending)
        let starts = api.calls.filter { $0 == "deviceStart" }.count

        let second = make(api, w)           // a fresh model, as after the tunnel was rebuilt
        await second.load()
        await second.resumePendingGitHub()
        XCTAssertEqual(second.githubFlowEntry?.id, "github", "the sheet is back")
        if case .waiting(let s) = second.github.phase { XCTAssertEqual(s.userCode, "ABCD-1234") } else { XCTFail("not waiting: \(second.github.phase)") }
        XCTAssertEqual(api.calls.filter { $0 == "deviceStart" }.count, starts, "no new code was requested")

        api.deviceStatusFn = { DeviceStatus(kind: .connected, login: "octocat") }
        api.githubStatusFn = { GitHubStatus(connected: true, deviceReady: true, login: "octocat") }
        await second.driveGitHubFlow()
        XCTAssertEqual(adds(api), 1); XCTAssertEqual(second.status(of: second.entries[0]), .connected(tools: 41))
    }

    func testLoginThatFinishedWhileAwayIsCompletedOnReturn() async {
        let api = FakeConnectAPI(); let w = World(); w.loggedIn = true
        let m = make(api, w); await m.load()
        CatalogModel.pendingGitHubEntry = "github"          // the login was started before the app left
        await m.resumePendingGitHub()
        XCTAssertEqual(adds(api), 1); XCTAssertNil(CatalogModel.pendingGitHubEntry)
        XCTAssertEqual(m.status(of: m.entries[0]), .connected(tools: 41))
    }

    func testNothingToResumeDoesNothing() async {
        let api = FakeConnectAPI(); let m = make(api, World()); await m.load()
        let before = api.calls.count
        await m.resumePendingGitHub()
        XCTAssertEqual(api.calls.count, before)
        CatalogModel.pendingGitHubEntry = "github"          // pending, but the login neither runs nor finished
        await m.resumePendingGitHub()
        XCTAssertNil(CatalogModel.pendingGitHubEntry); XCTAssertNil(m.githubFlowEntry)
    }
}

// MARK: - Screenshot (opt-in)

final class CatalogSnapshotTests: XCTestCase {
    /// Writes a rendering of the catalog screen, with fake data, to $BORDO_SNAPSHOT_CATALOG. No-op otherwise.
    @MainActor func testRenderCatalogScreen() async throws {
        guard let path = ProcessInfo.processInfo.environment["BORDO_SNAPSHOT_CATALOG"] else { throw XCTSkip("no BORDO_SNAPSHOT_CATALOG") }
        let api = FakeConnectAPI()
        let servers = [server("notion", tools: 14), server("linear", state: "needs_auth"),
                       server("sentry", state: "failed", error: "The provider refused the sign-in.")]
        api.serversFn = { servers }
        api.catalogFn = {
            [entry("github", name: "GitHub", auth: "github", category: "Code & DevOps", token: true, desc: "Repositories, issues, pull requests, code search"),
             entry("sentry", name: "Sentry", category: "Code & DevOps", desc: "Investigate errors and performance issues"),
             entry("vercel", name: "Vercel", category: "Code & DevOps", desc: "Projects, deployments and logs"),
             entry("context7", name: "Context7", auth: "none", category: "Code & DevOps", desc: "Up-to-date library documentation and code examples"),
             entry("notion", name: "Notion", desc: "Search and edit pages and databases"),
             entry("linear", name: "Linear", desc: "Issues, projects and cycles"),
             entry("atlassian", name: "Atlassian", desc: "Jira and Confluence"),
             entry("future", name: "Future Co", auth: "saml", category: "Business", desc: "Uses a sign-in this app does not know yet"),
             entry("stripe", name: "Stripe", category: "Business", desc: "Customers, payments, subscriptions and docs")]
        }
        let mcp = await MainActor.run { MCPListModel(api: api) { _, _ in callbackOK } }
        let host = UIHostingController(rootView: NavigationStack { CatalogView(api: api, mcp: mcp) })
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first, "no window scene in the test host")
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 1100)
        window.rootViewController = host
        window.isHidden = false
        window.makeKeyAndVisible()
        try await Task.sleep(for: .seconds(2))
        host.view.frame = window.bounds
        host.view.layoutIfNeeded()
        let img = UIGraphicsImageRenderer(bounds: window.bounds).image { _ in
            _ = host.view.drawHierarchy(in: window.bounds, afterScreenUpdates: true)
        }
        try XCTUnwrap(img.pngData()).write(to: URL(fileURLWithPath: path))
    }
}

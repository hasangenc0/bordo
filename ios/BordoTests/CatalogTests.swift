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
            [entry("github", name: "GitHub", auth: "token", category: "Code & DevOps", token: true, desc: "Repositories, issues, pull requests, code search"),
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

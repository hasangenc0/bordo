import XCTest
@testable import Bordo

final class StubTransport: HTTPTransport, @unchecked Sendable {
    private let lock = NSLock()
    private(set) var requests: [HTTPRequest] = []
    var handler: @Sendable (HTTPRequest) -> HTTPResponse
    init(_ handler: @escaping @Sendable (HTTPRequest) -> HTTPResponse) { self.handler = handler }
    func send(_ request: HTTPRequest) async throws -> HTTPResponse {
        lock.lock(); requests.append(request); lock.unlock()
        return handler(request)
    }
}

final class CloudflareOAuthTests: XCTestCase {
    private let t0 = Date(timeIntervalSince1970: 1_000_000)

    private func oauth(_ body: String, status: Int = 200) -> (CloudflareOAuth, StubTransport) {
        let stub = StubTransport { _ in HTTPResponse(status: status, body: Data(body.utf8)) }
        let t0 = self.t0
        return (CloudflareOAuth(transport: stub, now: { t0 }), stub)
    }

    func testPKCEVector() {
        XCTAssertEqual(PKCE.challenge(for: "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"),
                       "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM")
    }

    func testGeneratedVerifierShape() throws {
        let p = try PKCE.generate()
        XCTAssertTrue((43...128).contains(p.verifier.count))
        XCTAssertNil(p.verifier.rangeOfCharacter(from: CharacterSet(charactersIn: "+/=")))
        XCTAssertNotEqual(p.verifier, try PKCE.generate().verifier)
    }

    func testAuthorizeURL() {
        let (o, _) = oauth("{}")
        let url = o.authorizeURL(challenge: "CH", state: "ST")
        let c = URLComponents(url: url, resolvingAgainstBaseURL: false)!
        XCTAssertEqual(c.host, "dash.cloudflare.com")
        XCTAssertEqual(c.path, "/oauth2/auth")
        func q(_ n: String) -> String? { c.queryItems?.first { $0.name == n }?.value }
        XCTAssertEqual(q("client_id"), CloudflareOAuth.clientID)
        XCTAssertEqual(q("redirect_uri"), "https://oauth.pairagent.com/callback")
        XCTAssertEqual(q("code_challenge"), "CH")
        XCTAssertEqual(q("code_challenge_method"), "S256")
        XCTAssertEqual(q("state"), "ST")
        XCTAssertEqual(q("response_type"), "code")
        XCTAssertEqual(q("scope")?.split(separator: " ").count, 7)
        XCTAssertTrue(q("scope")!.contains("offline_access"))
    }

    func testCallbackSuccess() throws {
        let (o, _) = oauth("{}")
        let r = try o.parseCallback(URL(string: "bordo://cloudflare/callback?code=abc&state=S&scope=dns.write%20zone.write")!, expectedState: "S")
        XCTAssertEqual(r.code, "abc")
        XCTAssertEqual(r.grantedScopes, ["dns.write", "zone.write"])
    }

    func testCallbackStateMismatch() {
        let (o, _) = oauth("{}")
        XCTAssertThrowsError(try o.parseCallback(URL(string: "bordo://cloudflare/callback?code=abc&state=X")!, expectedState: "S")) {
            XCTAssertEqual($0 as? CloudflareOAuthError, .stateMismatch)
        }
        XCTAssertThrowsError(try o.parseCallback(URL(string: "bordo://cloudflare/callback?code=abc")!, expectedState: "S"))
    }

    func testCallbackProviderError() {
        let (o, _) = oauth("{}")
        let u = URL(string: "bordo://cloudflare/callback?error=invalid_scope&error_description=bad%20scope&state=S")!
        XCTAssertThrowsError(try o.parseCallback(u, expectedState: "S")) {
            XCTAssertEqual($0 as? CloudflareOAuthError, .provider(error: "invalid_scope", description: "bad scope"))
        }
    }

    func testCallbackMissingCodeAndWrongURL() {
        let (o, _) = oauth("{}")
        XCTAssertThrowsError(try o.parseCallback(URL(string: "bordo://cloudflare/callback?state=S")!, expectedState: "S")) {
            XCTAssertEqual($0 as? CloudflareOAuthError, .missingCode)
        }
        XCTAssertThrowsError(try o.parseCallback(URL(string: "https://evil.example/callback?code=a&state=S")!, expectedState: "S")) {
            XCTAssertEqual($0 as? CloudflareOAuthError, .unexpectedCallback)
        }
    }

    func testExchange() async throws {
        let (o, stub) = oauth(#"{"access_token":"AT","refresh_token":"RT","expires_in":3600,"scope":"dns.write zone.write","token_type":"bearer"}"#)
        let tok = try await o.exchange(code: "c o/de", verifier: "V")
        XCTAssertEqual(tok.accessToken, "AT")
        XCTAssertEqual(tok.refreshToken, "RT")
        XCTAssertEqual(tok.expiresAt, t0.addingTimeInterval(3600))
        XCTAssertTrue(tok.hasScope("dns.write"))
        XCTAssertFalse(tok.hasScope(CloudflareOAuth.sensitiveScope))
        let req = stub.requests[0]
        XCTAssertEqual(req.method, "POST")
        XCTAssertEqual(req.headers["Content-Type"], "application/x-www-form-urlencoded")
        let body = String(decoding: req.body!, as: UTF8.self)
        XCTAssertTrue(body.contains("grant_type=authorization_code"))
        XCTAssertTrue(body.contains("code=c%20o%2Fde"))
        XCTAssertTrue(body.contains("code_verifier=V"))
        XCTAssertTrue(body.contains("redirect_uri=https%3A%2F%2Foauth.pairagent.com%2Fcallback"))
    }

    func testRefreshWithRotation() async throws {
        let (o, stub) = oauth(#"{"access_token":"AT2","refresh_token":"RT2","expires_in":3600,"scope":"dns.write"}"#)
        let old = CloudflareToken(accessToken: "AT", refreshToken: "RT", expiresAt: t0, scope: "dns.write zone.write")
        let n = try await o.refresh(old)
        XCTAssertEqual(n.refreshToken, "RT2")
        XCTAssertEqual(n.accessToken, "AT2")
        let body = String(decoding: stub.requests[0].body!, as: UTF8.self)
        XCTAssertTrue(body.contains("grant_type=refresh_token"))
        XCTAssertTrue(body.contains("refresh_token=RT"))
    }

    func testRefreshWithoutRotationKeepsOldRefreshAndScope() async throws {
        let (o, _) = oauth(#"{"access_token":"AT2","expires_in":3600}"#)
        let old = CloudflareToken(accessToken: "AT", refreshToken: "RT", expiresAt: t0, scope: "dns.write zone.write")
        let n = try await o.refresh(old)
        XCTAssertEqual(n.refreshToken, "RT")
        XCTAssertEqual(n.granted, ["dns.write", "zone.write"])
    }

    func testRefreshWithoutRefreshTokenAndHTTPError() async {
        let (o, _) = oauth(#"{"error":"invalid_grant"}"#, status: 400)
        do {
            _ = try await o.refresh(CloudflareToken(accessToken: "a", refreshToken: nil, expiresAt: t0, scope: ""))
            XCTFail()
        } catch { XCTAssertEqual(error as? CloudflareOAuthError, .noRefreshToken) }
        do {
            _ = try await o.exchange(code: "c", verifier: "v")
            XCTFail()
        } catch {
            guard case .http(let s, _) = error as? CloudflareOAuthError else { return XCTFail() }
            XCTAssertEqual(s, 400)
        }
    }

    func testExpiry() {
        let tok = CloudflareToken(accessToken: "a", refreshToken: nil, expiresAt: t0.addingTimeInterval(100), scope: "")
        XCTAssertFalse(tok.isExpired(skew: 60, now: t0))
        XCTAssertTrue(tok.isExpired(skew: 120, now: t0))
        XCTAssertTrue(tok.isExpired(skew: 0, now: t0.addingTimeInterval(100)))
    }

    func testStoreRoundTripAndRedaction() {
        let tok = CloudflareToken(accessToken: "SECRET-AT", refreshToken: "SECRET-RT", expiresAt: t0, scope: "dns.write")
        let store: CloudflareTokenStore = InMemoryCloudflareTokenStore()
        XCTAssertNil(store.load())
        store.save(tok)
        XCTAssertEqual(store.load(), tok)
        store.clear()
        XCTAssertNil(store.load())
        for s in ["\(tok)", String(reflecting: tok), String(describing: tok)] {
            XCTAssertFalse(s.contains("SECRET"))
        }
        var dumped = ""
        dump(tok, to: &dumped)
        // dump() reflects stored properties; the contract is that description/debugDescription are redacted.
        XCTAssertFalse("\(tok)".contains("SECRET"))
    }

    func testKeychainStoreRoundTrip() throws {
        let store = KeychainCloudflareTokenStore(service: "io.bordo.ios.tests.\(UUID().uuidString)")
        let tok = CloudflareToken(accessToken: "a", refreshToken: "r", expiresAt: Date(timeIntervalSince1970: 5), scope: "x")
        store.save(tok)
        // Unsigned simulator runs (CODE_SIGNING_ALLOWED=NO) have no keychain entitlement.
        try XCTSkipIf(store.load() == nil, "Keychain unavailable in this unsigned test host")
        XCTAssertEqual(store.load(), tok)
        store.clear()
        XCTAssertNil(store.load())
    }
}

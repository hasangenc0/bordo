import XCTest
@testable import Bordo

final class BootCodeTests: XCTestCase {
    func testGeneratedCodeShape() throws {
        let c = try BootCode.generate()
        XCTAssertEqual(c.code.count, 16)
        XCTAssertTrue(c.code.allSatisfy { BootCode.alphabet.contains($0) })
        XCTAssertEqual(BootCode.alphabet.count, 31)
        XCTAssertFalse("\(c)".contains(c.code))
    }

    func testRejectionSamplingDiscardsBiasedBytes() throws {
        // 31 * 8 = 248: bytes 248...255 would favour the first letters under a plain modulo.
        var calls = 0
        let c = try BootCode.generate(random: { n in
            calls += 1
            return calls == 1 ? [UInt8](repeating: 255, count: n) + [248] : (0..<UInt8(n)).map { $0 % 31 }
        })
        XCTAssertEqual(c.code.count, 16)
        XCTAssertGreaterThanOrEqual(calls, 2)
        // the 255s were skipped, so the code starts from the 0,1,2,... run
        XCTAssertTrue(c.code.hasPrefix("ABCDEFGH"))
    }

    func testEveryByteBelowLimitIsUniformlyMapped() throws {
        var seen: [Character: Int] = [:]
        for b in 0..<248 { seen[BootCode.alphabet[b % 31], default: 0] += 1 }
        XCTAssertEqual(Set(seen.values), [8])
    }

    func testHashNormalizesAndIsLowercaseHex() {
        // sha256("ABCDEFGH23456789")
        let h = BootCode.hash("ABCDEFGH23456789")
        XCTAssertEqual(h.count, 64)
        XCTAssertEqual(h, h.lowercased())
        XCTAssertEqual(BootCode.hash("abcd efgh-2345 6789"), h)
        XCTAssertEqual(BootCode(code: "ABCDEFGH23456789").pairHash, h)
        XCTAssertEqual(BootCode.hash("abc"), "b5d4045c3f466fa91fe2cc6abe79232a1a57cdf104f7a26e716e0a1e2789df78")
    }

    func testRandomFailureSurfaces() {
        XCTAssertThrowsError(try BootCode.generate(random: { _ in throw CloudflareOAuthError.randomFailure }))
    }
}

final class BootConfigTests: XCTestCase {
    func testKeyOrderAndOmission() {
        var c = BootConfig()
        XCTAssertEqual(c.json(), #"{"version":1}"#)
        c.hostname = "agent.example.com"; c.tunnelToken = "tt"; c.pairHash = "ab"
        c.llmProvider = "deepseek"; c.llmKey = "k"; c.cloudflareAPIToken = "cf"; c.cliVersion = "v1.2.3"
        XCTAssertEqual(c.json(),
            #"{"version":1,"hostname":"agent.example.com","tunnel_token":"tt","pair_hash":"ab","llm_provider":"deepseek","llm_key":"k","cloudflare_api_token":"cf","cli_version":"v1.2.3"}"#)
        c.cloudflareAPIToken = ""; c.cliVersion = ""
        XCTAssertFalse(c.json().contains("cloudflare_api_token"))
    }

    func testEscaping() {
        var c = BootConfig()
        c.llmKey = "a\"b\\c/d<e>f&g\nh\ti\u{01}j\u{2028}k é"
        XCTAssertEqual(c.json(), #"{"version":1,"llm_key":"a\"b\\c/d<e>f&g\nh\ti\u0001j\u2028k é"}"#)
        // and it is valid JSON that round-trips
        let obj = try? JSONSerialization.jsonObject(with: Data(c.json().utf8)) as? [String: Any]
        XCTAssertEqual(obj?["llm_key"] as? String, c.llmKey)
    }
}

final class UserDataBuilderTests: XCTestCase {
    private let script = Data("#!/bin/sh\necho first boot\n".utf8)

    func testSelfContainedOutput() throws {
        var c = BootConfig()
        c.hostname = "agent.example.com"; c.tunnelToken = "TUNNEL-SECRET-123"; c.pairHash = "feedface"
        c.llmProvider = "anthropic"; c.llmKey = "sk-ant-SECRET"; c.cloudflareAPIToken = "CFSECRET"
        let yaml = try UserDataBuilder.build(c, script: script)

        XCTAssertTrue(yaml.hasPrefix("#cloud-config\nwrite_files:\n"))
        XCTAssertTrue(yaml.hasSuffix("runcmd:\n  - [ /usr/local/sbin/bordo-first-boot ]\n"))
        XCTAssertFalse(yaml.hasSuffix("\n\n"))

        let lines = yaml.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        func content(after path: String) -> Data? {
            guard let i = lines.firstIndex(of: "  - path: \(path)") else { return nil }
            let l = lines.dropFirst(i + 1).first { $0.hasPrefix("    content: ") }!
            return Data(base64Encoded: String(l.dropFirst("    content: ".count)))
        }
        XCTAssertEqual(String(decoding: content(after: "/etc/bordo/boot.json")!, as: UTF8.self), c.json())
        XCTAssertEqual(content(after: "/usr/local/sbin/bordo-first-boot"), script)
        XCTAssertTrue(yaml.contains("    permissions: \"0600\"\n    encoding: b64"))
        XCTAssertTrue(yaml.contains("    permissions: \"0755\"\n    encoding: b64"))
        XCTAssertEqual(yaml.components(separatedBy: "owner: root:root").count - 1, 2)

        // nothing secret outside the base64
        for secret in ["TUNNEL-SECRET-123", "sk-ant-SECRET", "CFSECRET", "feedface", "agent.example.com"] {
            XCTAssertFalse(yaml.contains(secret), secret)
        }
    }

    func testBase64IsStandardPaddedSingleLine() throws {
        let yaml = try UserDataBuilder.build(bootJSON: Data([0xfb, 0xff]), script: Data([0x01]))
        XCTAssertTrue(yaml.contains("content: +/8=\n"))  // standard alphabet, padded
        XCTAssertTrue(yaml.contains("content: AQ==\n"))
    }

    func testSizeLimit() {
        XCTAssertThrowsError(try UserDataBuilder.build(bootJSON: Data("{}".utf8), script: Data(count: 30_000))) {
            guard case UserDataError.tooLarge = $0 else { return XCTFail("\($0)") }
        }
    }

    /// Golden files written by the Go side (deploy/boot). Skipped until they exist in this tree.
    func testGoldenFixturesFromRepo() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        let dir = root.appendingPathComponent("deploy/boot")
        let paths = ["testdata/input.json", "testdata/boot.json", "testdata/user-data.golden", "first-boot.sh"].map { dir.appendingPathComponent($0) }
        try XCTSkipUnless(paths.allSatisfy { FileManager.default.fileExists(atPath: $0.path) },
                          "deploy/boot fixtures not present in this checkout; golden comparison skipped")
        let input = try JSONSerialization.jsonObject(with: Data(contentsOf: paths[0])) as! [String: Any]
        var c = BootConfig()
        c.version = input["version"] as? Int ?? 1
        c.hostname = input["hostname"] as? String ?? ""
        c.tunnelToken = input["tunnel_token"] as? String ?? ""
        c.pairHash = input["pair_hash"] as? String ?? ""
        c.llmProvider = input["llm_provider"] as? String ?? ""
        c.llmKey = input["llm_key"] as? String ?? ""
        c.cloudflareAPIToken = input["cloudflare_api_token"] as? String ?? ""
        c.hcloudToken = input["hcloud_token"] as? String ?? ""
        c.cliVersion = input["cli_version"] as? String ?? ""
        let wantBoot = try String(contentsOf: paths[1], encoding: .utf8).trimmingCharacters(in: .newlines)
        XCTAssertEqual(c.json(), wantBoot)
        let script = try Data(contentsOf: paths[3])
        let want = try String(contentsOf: paths[2], encoding: .utf8)
        XCTAssertEqual(try UserDataBuilder.build(bootJSON: Data(wantBoot.utf8), script: script), want)
    }
}

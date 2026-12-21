import Foundation

extension AgentClient {
    /// Ask the agent to send a test notification; the answer says what is missing when none arrives.
    func testPush() async throws -> String {
        let r = try await send("/push/test", method: "POST", body: [:])
        if let p = r["problem"].string, !p.isEmpty { return p }
        return "Sent. It should arrive in a moment."
    }
}

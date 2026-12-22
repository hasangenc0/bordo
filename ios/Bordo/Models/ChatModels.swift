import Foundation

struct ToolActivity: Equatable {
    enum Status { case running, done, error }
    var name: String
    var input: JSON
    var status: Status
    var data: JSON = .null
    var error: String = ""
    /// deep_research only: the stage it reports and how much it has read so far.
    var progress: String = ""
    var searches: Int = 0
    var pages: Int = 0
}

/// A picture on a message: the bytes when we have them (just sent, or already fetched), or the name to
/// fetch from the agent (a message loaded from the chat history).
struct MessageImage: Equatable, Identifiable {
    let id: String
    var mediaType = "image/jpeg"
    var data: Data?
    var name: String?
}

struct ChatMessage: Identifiable, Equatable {
    enum Role { case user, assistant }
    let id: String
    let role: Role
    var content: String
    var isError = false
    var tool: ToolActivity?
    /// What the turn that wrote this reply cost. Only the last reply of a turn has it.
    var usage: TurnUsage?
    /// True for messages the user typed in this session (kept when history arrives late).
    var isLocal = false
    /// Whether the agent has the message: sending (waiting for its acknowledgement), delivered, or
    /// failed (the connection dropped first; it is sent again when the app reconnects).
    enum Delivery { case sending, delivered, failed }
    var delivery: Delivery = .delivered
    var clientID: String?
    /// Pictures the user attached (user messages only).
    var images: [MessageImage] = []
}

struct ActionEvent: Identifiable, Equatable {
    enum Status: String { case auto_approved, approved, pending, failed }
    let id: String
    var kind: String
    var target: String
    var status: Status
    var ts: Date

    init?(json: JSON) {
        let id = json["action_id"].str
        guard !id.isEmpty else { return nil }
        self.id = id
        kind = json["action_kind"].string ?? "action"
        target = json["action_target"].str
        status = Status(rawValue: json["action_status"].str) ?? .auto_approved
        ts = json["action_ts"].double.map { Date(timeIntervalSince1970: $0 > 1e12 ? $0 / 1000 : $0) } ?? Date()
    }
}

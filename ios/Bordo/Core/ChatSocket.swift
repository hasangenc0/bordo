import Foundation

/// A frame from the agent's `/ws/chat` socket (see agent/internal/server/types.go).
struct ChatFrame {
    enum Kind: String { case message, tool_call, tool_result, usage, done, error, history, action, running, ack }
    let kind: Kind
    let json: JSON

    var content: String { json["content"].str }
    var toolName: String { json["tool_name"].str }
}

/// One WebSocket to the agent for one chat. Frames are delivered in order on `frames`;
/// the stream finishes when the socket closes.
final class ChatSocket: @unchecked Sendable {
    private let task: URLSessionWebSocketTask
    let frames: AsyncStream<ChatFrame>

    /// The socket's address: ws:// to the tunnel, wss:// to an https agent. Credentials travel in
    /// headers, never in the URL, so they do not end up in proxy or server logs.
    static func url(base: URL, chatID: String) -> URL {
        var comps = URLComponents(string: base.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + "/ws/chat")!
        comps.scheme = comps.scheme == "https" ? "wss" : "ws"
        comps.queryItems = [URLQueryItem(name: "chat_id", value: chatID)]
        return comps.url!
    }

    init(client: AgentClient, chatID: String) {
        var req = URLRequest(url: Self.url(base: client.baseURL, chatID: chatID))
        for (k, v) in client.authHeaders() { req.setValue(v, forHTTPHeaderField: k) }
        let cfg = URLSessionConfiguration.ephemeral
        if AgentClient.isLoopback(client.baseURL) { cfg.connectionProxyDictionary = [:] }
        let t = URLSession(configuration: cfg).webSocketTask(with: req)
        task = t
        frames = AsyncStream { cont in
            func loop() {
                t.receive { result in
                    switch result {
                    case .failure:
                        cont.finish()
                    case .success(let msg):
                        let data: Data?
                        switch msg {
                        case .string(let s): data = Data(s.utf8)
                        case .data(let d): data = d
                        @unknown default: data = nil
                        }
                        if let data, let json = JSON.parse(data), let kind = ChatFrame.Kind(rawValue: json["type"].str) {
                            cont.yield(ChatFrame(kind: kind, json: json))
                        }
                        loop()
                    }
                }
            }
            loop()
            cont.onTermination = { _ in t.cancel(with: .goingAway, reason: nil) }
        }
        t.resume()
    }

    func send(_ text: String, clientID: String, images: [ImageUpload] = []) async throws {
        var payload: JSON = ["type": "message", "content": .string(text), "client_id": .string(clientID)]
        if !images.isEmpty, case .object(var o) = payload {
            o["images"] = .array(images.map(\.json))
            payload = .object(o)
        }
        let data = try JSONEncoder().encode(payload)
        try await task.send(.string(String(decoding: data, as: UTF8.self)))
    }

    /// Ask the agent to abandon the turn in progress; it answers with a final `done` frame.
    func sendStop() async throws {
        let payload: JSON = ["type": "stop"]
        let data = try JSONEncoder().encode(payload)
        try await task.send(.string(String(decoding: data, as: UTF8.self)))
    }

    func close() { task.cancel(with: .goingAway, reason: nil) }
}

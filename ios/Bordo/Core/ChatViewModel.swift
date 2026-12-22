import Foundation
import SwiftUI

/// One conversation: owns the WebSocket, turns frames into messages/tool cards, and
/// mirrors the web console's `useWebSocket` behavior (history replay, tool-call pairing,
/// queued first message, reconnect).
@MainActor
final class ChatViewModel: ObservableObject {
    @Published private(set) var messages: [ChatMessage] = []
    @Published private(set) var actions: [ActionEvent] = []
    @Published private(set) var connected = false
    @Published private(set) var busy = false
    @Published private(set) var chatID: String?
    /// The slash commands the agent offers, for the menu above the composer.
    @Published private(set) var commands: [SlashCommand] = []
    /// What the running turn has used so far, and when it began, for "5m 22s · ↓ 33.1k tokens".
    @Published private(set) var liveUsage: TurnUsage?
    @Published private(set) var turnStart: Date?

    private let client: AgentClient
    private var socket: ChatSocket?
    private var reader: Task<Void, Never>?
    private var reconnect: Task<Void, Never>?
    private var epoch = 0
    private var seq = 0
    private struct Outgoing { let text: String; let images: [ImageUpload] }
    private var queued: [Outgoing] = []
    private var outbox = Outbox()

    /// What the agent is doing right now ("Reading Dockerfile"), for the thinking indicator.
    var statusLine: String? {
        messages.last(where: { $0.tool?.status == .running })?.tool.map(ToolCard.title(for:))
    }

    /// The last real reply, which is the one that gets the copy/share bar once the turn is over.
    var lastReplyID: String? {
        messages.last(where: { $0.role == .assistant && $0.tool == nil && !$0.isError && !$0.content.isEmpty })?.id
    }

    /// Called after a turn finishes so the list can pick up the server-generated title.
    var onTurnDone: (() -> Void)?

    init(client: AgentClient) { self.client = client }

    func loadCommands() async { commands = await client.commands() }

    private func nextID(_ p: String) -> String { seq += 1; return "\(p)-\(seq)" }

    func open(_ id: String?) {
        close()
        epoch += 1
        messages = []
        actions = []
        busy = false
        queued = []
        outbox.removeAll()
        chatID = id
        if let id { connect(id, epoch: epoch) }
    }

    func close() {
        epoch += 1
        reconnect?.cancel()
        reader?.cancel()
        socket?.close()
        socket = nil
        connected = false
    }

    /// Re-establish after the app returns from the background.
    func resume() {
        guard let id = chatID, !connected else { return }
        connect(id, epoch: epoch)
    }

    func send(_ text: String, images: [ImageUpload] = []) async {
        let t = text.trimmed
        guard !t.isEmpty || !images.isEmpty, !busy else { return }
        let out = Outgoing(text: t, images: images)
        if chatID == nil {
            // A brand-new conversation gets its chat (and socket) on the first message.
            guard let s = try? await client.createChat() else {
                messages.append(ChatMessage(id: nextID("e"), role: .assistant, content: "Couldn't start a new chat.", isError: true))
                return
            }
            chatID = s.id
            queued.append(out)
            connect(s.id, epoch: epoch)
            return
        }
        if let socket, connected { transmit(out, on: socket) } else { queued.append(out) }
    }

    /// Which of the chat's user messages (0-based) this is. The agent stores only user messages and
    /// final replies, so this ordinal, not a row position, is what both sides can agree on.
    func userIndex(of id: String) -> Int? {
        guard let i = messages.firstIndex(where: { $0.id == id }), messages[i].role == .user, messages[i].tool == nil else { return nil }
        return messages[..<i].filter { $0.role == .user && $0.tool == nil }.count
    }

    /// Retry a message (same text) or replace it with an edit: the message and everything the agent
    /// did after it are dropped, on the agent and here, and the text is sent again.
    func resend(from id: String, text: String) async {
        let t = text.trimmed
        let original = messages.first { $0.id == id }
        guard !t.isEmpty || !(original?.images.isEmpty ?? true), !busy, let chat = chatID, let n = userIndex(of: id) else { return }
        // The pictures go with the message: read them back before the old copy is dropped.
        let pictures = await uploads(of: original?.images ?? [], chat: chat)
        do { try await client.truncateChat(chat, userIndex: n) } catch {
            messages.append(ChatMessage(id: nextID("e"), role: .assistant, content: "Couldn't \(t == messages.first { $0.id == id }?.content ? "retry" : "edit") that message: \(error.localizedDescription)", isError: true))
            return
        }
        if let i = messages.firstIndex(where: { $0.id == id }) { messages.removeSubrange(i...) }
        await send(t, images: pictures)
    }

    private static let imageCache = NSCache<NSString, NSData>()

    /// The bytes of a picture stored with this chat, cached so scrolling does not fetch it again.
    func imageData(_ name: String) async -> Data? {
        guard let chat = chatID else { return nil }
        let key = "\(chat)/\(name)" as NSString
        if let hit = Self.imageCache.object(forKey: key) { return hit as Data }
        guard let d = try? await client.chatImage(chat: chat, name: name) else { return nil }
        Self.imageCache.setObject(d as NSData, forKey: key)
        return d
    }

    /// The pictures of a message as uploads, fetching any that only exist on the agent.
    private func uploads(of images: [MessageImage], chat: String) async -> [ImageUpload] {
        var out: [ImageUpload] = []
        for im in images {
            if let d = im.data { out.append(ImageUpload(data: d, mediaType: im.mediaType)); continue }
            if let n = im.name, let d = try? await client.chatImage(chat: chat, name: n) { out.append(ImageUpload(data: d, mediaType: im.mediaType)) }
        }
        return out
    }

    /// A new chat with the conversation as it was before this message. The original is untouched.
    func fork(from id: String) async -> ChatSession? {
        guard !busy, let chat = chatID, let n = userIndex(of: id) else { return nil }
        do { return try await client.forkChat(chat, userIndex: n) } catch {
            messages.append(ChatMessage(id: nextID("e"), role: .assistant, content: "Couldn't fork the chat: \(error.localizedDescription)", isError: true))
            return nil
        }
    }

    /// Stop the turn the agent is working on. It keeps what it did and says it stopped.
    func stop() {
        guard let socket, connected else { return }
        Task { try? await socket.sendStop() }
    }

    private func transmit(_ out: Outgoing, on socket: ChatSocket) {
        busy = true
        liveUsage = nil
        turnStart = Date()
        let entry = outbox.add(out.text, images: out.images)
        var msg = ChatMessage(id: nextID("local"), role: .user, content: out.text, isLocal: true, delivery: .sending, clientID: entry.clientID)
        msg.images = out.images.map { MessageImage(id: $0.id, mediaType: $0.mediaType, data: $0.data) }
        messages.append(msg)
        deliver(entry, on: socket)
    }

    /// Send one outbox entry. A failed write leaves it pending: it goes out again, with the same id,
    /// when the app reconnects, and the agent ignores it if it already has it.
    private func deliver(_ entry: Outbox.Entry, on socket: ChatSocket) {
        Task {
            do { try await socket.send(entry.text, clientID: entry.clientID, images: entry.images) } catch {
                self.setDelivery(.failed, for: entry.clientID)
            }
        }
    }

    private func setDelivery(_ d: ChatMessage.Delivery, for clientID: String) {
        if let i = messages.firstIndex(where: { $0.clientID == clientID }) { messages[i].delivery = d }
    }

    /// Tap on "Not delivered": try again now.
    func retryUndelivered(_ id: String) {
        guard let socket, connected, let m = messages.first(where: { $0.id == id }), let cid = m.clientID,
              let e = outbox.entries.first(where: { $0.clientID == cid }) else { return }
        setDelivery(.sending, for: cid)
        deliver(e, on: socket)
    }

    /// Mark everything still waiting as not delivered (the socket just closed).
    private func failPending() {
        for e in outbox.entries { setDelivery(.failed, for: e.clientID) }
    }

    /// After a reconnect, send again what the agent never acknowledged.
    private func resendPending(on socket: ChatSocket) {
        for e in outbox.entries {
            setDelivery(.sending, for: e.clientID)
            deliver(e, on: socket)
        }
    }

    private func connect(_ id: String, epoch e: Int) {
        reader?.cancel()
        socket?.close()
        let s = ChatSocket(client: client, chatID: id)
        socket = s
        reader = Task { [weak self] in
            // The socket has no explicit "open" callback; the first frame or a successful
            // send proves the link. Treat creation as connected and let `done`/close correct it.
            await MainActor.run { guard let self, self.epoch == e else { return }; self.connected = true; self.flushQueue(on: s); self.resendPending(on: s) }
            for await frame in s.frames {
                guard let self, self.epoch == e else { return }
                self.handle(frame)
            }
            guard let self, self.epoch == e else { return }
            self.connected = false
            self.busy = false
            self.failPending()
            self.scheduleReconnect(id, epoch: e)
        }
    }

    private func flushQueue(on s: ChatSocket) {
        let q = queued
        queued = []
        for o in q { transmit(o, on: s) }
    }

    private func scheduleReconnect(_ id: String, epoch e: Int) {
        reconnect?.cancel()
        reconnect = Task { [weak self] in
            try? await Task.sleep(for: .seconds(3))
            guard !Task.isCancelled, let self, self.epoch == e else { return }
            self.connect(id, epoch: e)
        }
    }

    func handle(_ f: ChatFrame) {
        switch f.kind {
        case .history:
            let past = f.json["messages"].array.enumerated().compactMap { i, m -> ChatMessage? in
                let role: ChatMessage.Role = m["role"].str == "user" ? .user : .assistant
                let pictures = m["images"].array.compactMap { im -> MessageImage? in
                    let name = im["name"].str
                    return name.isEmpty ? nil : MessageImage(id: name, mediaType: im["media_type"].string ?? "image/jpeg", name: name)
                }
                guard !m["content"].str.isEmpty || !pictures.isEmpty else { return nil }
                var msg = ChatMessage(id: "history-\(i)", role: role, content: m["content"].str)
                msg.usage = TurnUsage(json: m["usage"])
                msg.images = pictures
                return msg
            }
            // A message whose acknowledgement was lost may already be in the stored chat.
            let arrived = Set(outbox.reconcile(withLastUserText: f.json["messages"].array.last(where: { $0["role"].str == "user" })?["content"].string))
            messages = past + messages.filter { $0.isLocal && !arrived.contains($0.clientID ?? "") }
        case .ack:
            let id = f.json["client_id"].str
            if outbox.ack(id) { setDelivery(.delivered, for: id) }
        case .running:
            // A turn started earlier is still going (we reconnected mid-task); the frames that
            // follow replay what we missed. The agent keeps working while the app is closed.
            busy = true
        case .message:
            guard !f.content.isEmpty else { return }
            messages.append(ChatMessage(id: nextID("a"), role: .assistant, content: f.content))
        case .error:
            busy = false
            // The agent refused a message outright (a picture it cannot take): it will not be sent
            // again, so drop it from the list and say why.
            let refused = f.json["client_id"].str
            if !refused.isEmpty, outbox.reject(refused) { messages.removeAll { $0.clientID == refused } }
            messages.append(ChatMessage(id: nextID("e"), role: .assistant, content: f.content.nonEmpty ?? "Something went wrong", isError: true))
        case .tool_call:
            if f.toolName == "show_ui" { return } // the card itself arrives as a message
            if ResearchProgress.absorb(f.toolName, into: &messages) { return }
            messages.append(ChatMessage(id: nextID("t"), role: .assistant, content: "",
                                        tool: ToolActivity(name: f.toolName.nonEmpty ?? "tool", input: f.json["input"], status: .running)))
        case .tool_result:
            if f.toolName == "show_ui" { return } // a rejected card is for the model to fix, not the user
            // Calls finish in order, so resolve the oldest one still running for this tool.
            if let i = messages.firstIndex(where: { $0.tool?.status == .running && $0.tool?.name == f.toolName }) {
                let err = f.json["error"].str
                messages[i].tool?.status = err.isEmpty ? .done : .error
                messages[i].tool?.data = f.json["data"]
                messages[i].tool?.error = err
            }
        case .usage:
            if let u = TurnUsage(json: f.json["usage"]) {
                liveUsage = u
                turnStart = Date().addingTimeInterval(-u.seconds) // the agent's clock, so a reconnect shows the true time
            }
        case .done:
            busy = false
            liveUsage = nil
            turnStart = nil
            for i in messages.indices where messages[i].tool?.status == .running { messages[i].tool?.status = .done }
            // The turn's cost goes on its last reply.
            if let usage = TurnUsage(json: f.json["usage"]),
               let i = messages.lastIndex(where: { $0.role == .assistant && $0.tool == nil && !$0.isError && !$0.content.isEmpty }),
               !messages[i...].contains(where: { $0.role == .user }) {
                messages[i].usage = usage
            }
            onTurnDone?()
        case .action:
            guard let ev = ActionEvent(json: f.json) else { return }
            if let i = actions.firstIndex(where: { $0.id == ev.id }) { actions[i] = ev } else { actions.insert(ev, at: 0) }
        }
    }

    func decide(_ action: ActionEvent, approve: Bool) async {
        do {
            try await client.decide(approval: action.id, approve: approve)
            if let i = actions.firstIndex(where: { $0.id == action.id }) { actions[i].status = approve ? .approved : .failed }
        } catch {
            messages.append(ChatMessage(id: nextID("e"), role: .assistant, content: "Couldn't \(approve ? "approve" : "reject") that action: \(error.localizedDescription)", isError: true))
        }
    }
}

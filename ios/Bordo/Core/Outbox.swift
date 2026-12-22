import Foundation

/// Messages the user sent that the agent has not acknowledged yet. Each carries an id the agent
/// remembers, so sending one again after a dropped connection never runs the request twice.
struct Outbox: Equatable {
    struct Entry: Equatable {
        let clientID: String
        let text: String
        var images: [ImageUpload] = []
    }

    private(set) var entries: [Entry] = []

    var isEmpty: Bool { entries.isEmpty }

    mutating func add(_ text: String, images: [ImageUpload] = [], id: String = UUID().uuidString) -> Entry {
        let e = Entry(clientID: id, text: text, images: images)
        entries.append(e)
        return e
    }

    /// The agent has the message. Returns false for an id we are not waiting on.
    @discardableResult
    mutating func ack(_ id: String) -> Bool {
        guard let i = entries.firstIndex(where: { $0.clientID == id }) else { return false }
        entries.remove(at: i)
        return true
    }

    /// After reconnecting the agent sends the stored chat. A pending message whose text is the last
    /// thing the user said there did arrive (only its ack was lost). Returns the ids that did.
    mutating func reconcile(withLastUserText last: String?) -> [String] {
        guard let last, let e = entries.first(where: { $0.text == last }) else { return [] }
        entries.removeAll { $0.clientID == e.clientID }
        return [e.clientID]
    }

    /// The agent refused the message (for example a picture it cannot take), so it will not be sent
    /// again. Returns false for an id we are not waiting on.
    @discardableResult
    mutating func reject(_ id: String) -> Bool { ack(id) }

    mutating func removeAll() { entries = [] }
}

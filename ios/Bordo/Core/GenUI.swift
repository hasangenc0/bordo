import Foundation

/// A card the agent drew with its `show_ui` tool. The agent validates it and writes it into the
/// reply as a ```bordo-ui block (see agent/internal/server/genui.go and docs/guides/generative-ui.md).
/// The app draws a fixed set of components; nothing in a spec is ever executed.
struct GenUISpec: Equatable {
    static let fence = "bordo-ui"
    static let supportedVersion = 1

    enum State: String { case ok, warn, error, info, pending }

    struct Item: Equatable { var title: String; var subtitle: String; var state: State? }
    struct Button: Equatable { var label: String; var send: String }

    enum Component: Equatable {
        case text(String, style: String)
        case status(label: String, state: State, detail: String)
        case keyValue([(label: String, value: String)])
        case table(columns: [String], rows: [[String]])
        case list([Item])
        case progress(value: Double, label: String, detail: String)
        case chart(kind: String, labels: [String], values: [Double], title: String, unit: String)
        case buttons([Button])
        case link(label: String, url: URL)
        /// A type this app version does not know. Shown as a quiet note, not an error.
        case unsupported(String)

        static func == (a: Component, b: Component) -> Bool { String(describing: a) == String(describing: b) }
    }

    var title: String
    var components: [Component]

    /// Reads the JSON inside the block. Returns nil when it is not a spec this app can use, so the
    /// caller can fall back to showing the text.
    static func parse(_ source: String) -> GenUISpec? {
        guard let root = JSON.parse(source), case .object = root else { return nil }
        guard (root["v"].double ?? 0) <= Double(supportedVersion) else { return nil } // a newer agent than this app
        let comps = root["components"].array.map(component)
        guard !comps.isEmpty else { return nil }
        return GenUISpec(title: root["title"].str, components: comps)
    }

    private static func state(_ j: JSON) -> State? { State(rawValue: j.str) }

    private static func component(_ j: JSON) -> Component {
        switch j["type"].str {
        case "text":
            return .text(j["text"].str, style: j["style"].str)
        case "status":
            return .status(label: j["label"].str, state: state(j["state"]) ?? .info, detail: j["detail"].str)
        case "key_value":
            return .keyValue(j["items"].array.map { (label: $0["label"].str, value: $0["value"].str) })
        case "table":
            return .table(columns: j["columns"].array.map(\.str), rows: j["rows"].array.map { $0.array.map(\.str) })
        case "list":
            return .list(j["items"].array.map { Item(title: $0["title"].str, subtitle: $0["subtitle"].str, state: state($0["state"])) })
        case "progress":
            return .progress(value: min(max(j["value"].double ?? 0, 0), 1), label: j["label"].str, detail: j["detail"].str)
        case "chart":
            return .chart(kind: j["kind"].str == "line" ? "line" : "bar", labels: j["labels"].array.map(\.str),
                          values: j["values"].array.map { $0.double ?? 0 }, title: j["title"].str, unit: j["unit"].str)
        case "buttons":
            return .buttons(j["buttons"].array.compactMap {
                let l = $0["label"].str, s = $0["send"].str
                return l.isEmpty || s.isEmpty ? nil : Button(label: l, send: s)
            })
        case "link":
            // Only https links are ever opened, whatever the agent sent.
            guard let u = URL(string: j["url"].str), u.scheme == "https", u.host != nil else { return .unsupported("link") }
            return .link(label: j["label"].str.isEmpty ? (u.host ?? "Open") : j["label"].str, url: u)
        case let other:
            return .unsupported(other)
        }
    }
}

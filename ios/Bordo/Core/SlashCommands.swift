import Foundation

/// A command the agent understands when a message starts with "/". The list comes from the agent,
/// so the app offers only what the connected agent supports.
struct SlashCommand: Identifiable, Equatable {
    let name: String
    let description: String
    /// What may follow the name, shown after it: "[what to keep]".
    let hint: String
    var id: String { name }

    init(name: String, description: String, hint: String = "") {
        self.name = name; self.description = description; self.hint = hint
    }

    init(json: JSON) {
        self.init(name: json["name"].str, description: json["description"].str, hint: json["hint"].str)
    }

    /// What tapping the command puts in the composer: ready for the user to add a detail or send.
    var insertion: String { "/\(name) " }
}

enum SlashCommands {
    /// The commands to offer for what has been typed so far. A menu shows only while the user is
    /// still typing the command's name: once there is a space, or the text is not a slash command,
    /// it goes away. Names starting with the typed text come first, then names containing it.
    static func matching(_ draft: String, in commands: [SlashCommand]) -> [SlashCommand] {
        guard draft.hasPrefix("/") else { return [] }
        let typed = String(draft.dropFirst())
        if typed.contains(where: { $0.isWhitespace }) { return [] }
        let q = typed.lowercased()
        if q.isEmpty { return commands }
        let starts = commands.filter { $0.name.lowercased().hasPrefix(q) }
        let contains = commands.filter { !$0.name.lowercased().hasPrefix(q) && $0.name.lowercased().contains(q) }
        return starts + contains
    }
}

import Foundation
import SwiftUI

/// Groups the chat list the way Claude's app does: Today, Yesterday, Previous 7 days, ...
enum ChatGrouping {
    struct Section: Identifiable, Equatable {
        let title: String
        let chats: [ChatSession]
        var id: String { title }
    }

    static func sections(_ chats: [ChatSession], now: Date = Date(), calendar: Calendar = .current) -> [Section] {
        let sorted = chats.sorted { ($0.updatedAt ?? .distantPast) > ($1.updatedAt ?? .distantPast) }
        let today = calendar.startOfDay(for: now)
        var buckets: [(title: String, chats: [ChatSession])] = []

        for c in sorted {
            let title: String
            if let d = c.updatedAt {
                let days = calendar.dateComponents([.day], from: calendar.startOfDay(for: d), to: today).day ?? 0
                switch days {
                case ..<1: title = "Today"
                case 1: title = "Yesterday"
                case 2...7: title = "Previous 7 days"
                case 8...30: title = "Previous 30 days"
                default: title = "Earlier"
                }
            } else {
                title = "Earlier"
            }
            if let i = buckets.firstIndex(where: { $0.title == title }) { buckets[i].chats.append(c) }
            else { buckets.append((title, [c])) }
        }
        return buckets.map { Section(title: $0.title, chats: $0.chats) }
    }

    /// Case-insensitive title match; an empty query keeps everything.
    static func filter(_ chats: [ChatSession], query: String) -> [ChatSession] {
        let q = query.trimmed.lowercased()
        return q.isEmpty ? chats : chats.filter { $0.displayTitle.lowercased().contains(q) }
    }
}

/// A conversation as Markdown, for Share and Copy. Tool calls and errors are left out: the
/// reader wants the dialogue, not the agent's plumbing.
enum Transcript {
    static func markdown(title: String, messages: [ChatMessage]) -> String {
        var out = ["# \(title)"]
        for m in messages where m.tool == nil && !m.isError && !m.content.trimmed.isEmpty {
            out.append("**\(m.role == .user ? "You" : "Bordo"):**\n\(m.content.trimmed)")
        }
        return out.joined(separator: "\n\n")
    }
}

enum Greeting {
    static func text(hour: Int) -> String {
        switch hour {
        case 5..<12: return "Good morning"
        case 12..<17: return "Good afternoon"
        case 17..<22: return "Good evening"
        default: return "Hello"
        }
    }
}

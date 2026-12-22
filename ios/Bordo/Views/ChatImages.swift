import SwiftUI
import UIKit

/// How a picture on a stored message is fetched from the agent. ChatView provides it; without one
/// (previews, tests) only pictures whose bytes are already on the message can show.
private struct ChatImageLoaderKey: EnvironmentKey {
    static let defaultValue: (String) async -> Data? = { _ in nil }
}

extension EnvironmentValues {
    var chatImageLoader: (String) async -> Data? {
        get { self[ChatImageLoaderKey.self] }
        set { self[ChatImageLoaderKey.self] = newValue }
    }
}

/// A square-cropped preview of picture bytes (the composer strip).
struct ThumbnailView: View {
    let data: Data
    var body: some View {
        if let ui = UIImage(data: data) {
            Image(uiImage: ui).resizable().scaledToFill()
        } else {
            Color(.tertiarySystemFill).overlay(Image(systemName: "photo").foregroundStyle(.secondary))
        }
    }
}

/// The pictures of one user message, inside its bubble column: one large, several as a small grid.
struct MessagePictures: View {
    let images: [MessageImage]

    var body: some View {
        let side: CGFloat = images.count == 1 ? 220 : 108
        let cols = [GridItem(.fixed(side), spacing: 6), GridItem(.fixed(side), spacing: 6)]
        LazyVGrid(columns: images.count == 1 ? [GridItem(.fixed(side))] : cols, alignment: .trailing, spacing: 6) {
            ForEach(images) { MessagePicture(image: $0, side: side) }
        }
        .fixedSize()
    }
}

struct MessagePicture: View {
    let image: MessageImage
    let side: CGFloat
    @Environment(\.chatImageLoader) private var load
    @State private var fetched: Data?
    @State private var failed = false

    var body: some View {
        Group {
            if let d = image.data ?? fetched, let ui = UIImage(data: d) {
                Image(uiImage: ui).resizable().scaledToFill()
            } else if failed {
                Color(.tertiarySystemFill).overlay(Image(systemName: "photo.badge.exclamationmark").foregroundStyle(.secondary))
            } else {
                Color(.tertiarySystemFill).overlay(ProgressView())
            }
        }
        .frame(width: side, height: side)
        .clipShape(RoundedRectangle(cornerRadius: 16, style: .continuous))
        .accessibilityLabel(failed ? "Picture is no longer available" : "Attached picture")
        .task(id: image.id) {
            guard image.data == nil, fetched == nil, let name = image.name else { return }
            if let d = await load(name) { fetched = d } else { failed = true }
        }
    }
}

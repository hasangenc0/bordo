import Foundation
import ImageIO
import UniformTypeIdentifiers

/// A picture ready to send with a chat message: already shrunk and re-encoded as JPEG.
struct ImageUpload: Equatable, Identifiable {
    let id: String
    let data: Data
    var mediaType = "image/jpeg"

    init(id: String = UUID().uuidString, data: Data, mediaType: String = "image/jpeg") {
        self.id = id
        self.data = data
        self.mediaType = mediaType
    }

    /// The wire form: `{"media_type": "...", "data": "<base64>"}`.
    var json: JSON { ["media_type": .string(mediaType), "data": .string(data.base64EncodedString())] }
}

/// Turns whatever the photo picker hands over (HEIC, PNG, a 48-megapixel JPEG) into a modest JPEG, so a
/// message stays far below the agent's 5 MB-per-picture limit and uploads quickly on mobile data.
enum ImageAttachments {
    /// The agent accepts up to this many pictures per message.
    static let maxCount = 4
    /// Longest side after shrinking, in pixels. Larger images are scaled down; smaller ones are kept.
    static let maxEdge = 1568
    static let quality: CGFloat = 0.8
    /// Stay under the agent's 5 MB limit even for a picture that compresses badly.
    static let maxBytes = 4_000_000

    /// nil when the data is not an image the system can read.
    static func prepare(_ raw: Data) -> ImageUpload? {
        guard let src = CGImageSourceCreateWithData(raw as CFData, nil) else { return nil }
        let opts: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true, // apply the camera's rotation
            kCGImageSourceThumbnailMaxPixelSize: maxEdge,
        ]
        guard var cg = CGImageSourceCreateThumbnailAtIndex(src, 0, opts as CFDictionary) else { return nil }
        // Flatten transparency onto white: JPEG has no alpha, and a transparent screenshot would go black.
        if let flat = flattened(cg) { cg = flat }
        var q = quality
        while true {
            guard let data = encode(cg, quality: q) else { return nil }
            if data.count <= maxBytes || q <= 0.3 { return data.count <= maxBytes ? ImageUpload(data: data) : nil }
            q -= 0.15
        }
    }

    static func pixelSize(of data: Data) -> (width: Int, height: Int)? {
        guard let src = CGImageSourceCreateWithData(data as CFData, nil),
              let p = CGImageSourceCopyPropertiesAtIndex(src, 0, nil) as? [CFString: Any],
              let w = p[kCGImagePropertyPixelWidth] as? Int, let h = p[kCGImagePropertyPixelHeight] as? Int else { return nil }
        return (w, h)
    }

    private static func encode(_ image: CGImage, quality: CGFloat) -> Data? {
        let out = NSMutableData()
        guard let dest = CGImageDestinationCreateWithData(out, UTType.jpeg.identifier as CFString, 1, nil) else { return nil }
        CGImageDestinationAddImage(dest, image, [kCGImageDestinationLossyCompressionQuality: quality] as CFDictionary)
        return CGImageDestinationFinalize(dest) ? out as Data : nil
    }

    private static func flattened(_ image: CGImage) -> CGImage? {
        switch image.alphaInfo {
        case .none, .noneSkipFirst, .noneSkipLast: return nil
        default: break
        }
        guard let ctx = CGContext(data: nil, width: image.width, height: image.height, bitsPerComponent: 8, bytesPerRow: 0,
                                  space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue) else { return nil }
        let rect = CGRect(x: 0, y: 0, width: image.width, height: image.height)
        ctx.setFillColor(CGColor(red: 1, green: 1, blue: 1, alpha: 1))
        ctx.fill(rect)
        ctx.draw(image, in: rect)
        return ctx.makeImage()
    }
}

import Foundation

enum PairingError: Error, Equatable, LocalizedError {
    case invalidCode
    case rateLimited
    case tooManyDevices
    case unavailable
    case server(status: Int)
    case malformedResponse

    var errorDescription: String? {
        switch self {
        case .invalidCode: return "The server did not accept this phone's pairing code."
        case .rateLimited: return "The server is limiting pairing attempts. Wait a minute and try again."
        case .tooManyDevices: return "This server already has the maximum number of paired devices."
        case .unavailable: return "The server is not ready to pair yet."
        case .server(let s): return "The server could not pair this phone (HTTP \(s))."
        case .malformedResponse: return "The server's pairing reply was not understood."
        }
    }

    /// Worth trying again with the same code.
    var isRetryable: Bool {
        switch self {
        case .rateLimited, .unavailable, .malformedResponse: return true
        case .server(let s): return s >= 500
        default: return false
        }
    }
}

struct PairedDevice: Equatable, CustomStringConvertible, CustomDebugStringConvertible {
    var deviceID: String
    var token: String
    var description: String { "PairedDevice(\(deviceID), <redacted>)" }
    var debugDescription: String { description }
}

/// The unauthenticated end of pairing (agent/internal/server/pair.go): the code goes in, a device
/// token starting `bdv_` comes out, exactly once.
struct PairingClient: Sendable {
    var transport: HTTPTransport

    func complete(baseURL: URL, code: String, deviceName: String) async throws -> PairedDevice {
        let body: [String: Any] = ["code": code, "device_name": deviceName]
        let req = HTTPRequest(url: baseURL.appendingPathComponent("pair/complete"), method: "POST",
                              headers: ["Content-Type": "application/json", "Accept": "application/json"],
                              body: try JSONSerialization.data(withJSONObject: body, options: [.sortedKeys]))
        let resp = try await transport.send(req)
        switch resp.status {
        case 200..<300:
            struct R: Decodable { var device_id: String?; var token: String? }
            guard let r = try? JSONDecoder().decode(R.self, from: resp.body), let t = r.token, t.hasPrefix("bdv_") else {
                throw PairingError.malformedResponse
            }
            return PairedDevice(deviceID: r.device_id ?? "", token: t)
        case 401: throw PairingError.invalidCode
        case 409: throw PairingError.tooManyDevices
        case 429: throw PairingError.rateLimited
        case 502, 503, 504, 530: throw PairingError.unavailable
        default: throw PairingError.server(status: resp.status)
        }
    }
}

/// Is the agent answering through the tunnel yet? Anything but a 200 (Cloudflare answers 502/530
/// while the connector is still starting) or a network error means not yet.
struct HealthProbe: Sendable {
    var transport: HTTPTransport

    func isUp(baseURL: URL) async -> Bool {
        let req = HTTPRequest(url: baseURL.appendingPathComponent("healthz"), method: "GET", headers: ["Accept": "application/json"], fresh: true)
        guard let r = try? await transport.send(req) else { return false }
        return r.status == 200
    }
}

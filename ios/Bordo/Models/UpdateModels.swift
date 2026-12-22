import Foundation

// MARK: Updates (GET /ops/update/status)
//
// The agent forwards the supervisor's answer and adds `supervisor` (false when the helper is not
// running). Built from loose JSON like the other ops models, so a newer agent can add fields freely.

/// Where an update or rollback stands. Anything this app version does not know is kept as `.unknown`.
enum UpdatePhase: Equatable {
    case idle, pulling, updating, verifying, rollingBack, succeeded, rolledBack, failed
    case unknown(String)

    init(_ raw: String) {
        switch raw {
        case "", "idle": self = .idle
        case "pulling": self = .pulling
        case "updating": self = .updating
        case "verifying": self = .verifying
        case "rolling_back": self = .rollingBack
        case "succeeded": self = .succeeded
        case "rolled_back": self = .rolledBack
        case "failed": self = .failed
        default: self = .unknown(raw)
        }
    }

    /// Still working: the app keeps polling.
    var isRunning: Bool {
        switch self {
        case .pulling, .updating, .verifying, .rollingBack: return true
        default: return false
        }
    }

    /// Ended, one way or the other.
    var isFinished: Bool {
        switch self {
        case .succeeded, .rolledBack, .failed: return true
        default: return false
        }
    }
}

/// One service's part of the running (or last) update.
struct UpdateStep: Equatable, Identifiable {
    var id: String { service }
    let service: String
    /// pending, pulled, updating, verifying, done, failed, rolled_back
    let status: String
    let error: String?

    init(json: JSON) {
        service = json["service"].str
        status = json["status"].str
        error = json["error"].string.flatMap { $0.isEmpty ? nil : $0 }
    }

    init(service: String, status: String, error: String? = nil) {
        self.service = service; self.status = status; self.error = error
    }

    /// Plain words for the status.
    var label: String {
        switch status {
        case "pending": return "Waiting"
        case "pulled": return "Downloaded"
        case "updating": return "Restarting"
        case "verifying": return "Checking it works"
        case "done": return "Updated"
        case "failed": return "Failed"
        case "rolled_back": return "Put back"
        default: return status.isEmpty ? "Waiting" : status
        }
    }
}

/// The `update` object: progress of the running or last finished update.
struct UpdateProgress: Equatable {
    let phase: UpdatePhase
    /// "update" or "rollback"
    let kind: String
    let targetVersion: String
    let message: String
    let steps: [UpdateStep]
    let startedAt: String
    let finishedAt: String

    init(json: JSON) {
        phase = UpdatePhase(json["phase"].str)
        kind = json["kind"].str
        targetVersion = json["target_version"].str
        message = json["message"].str
        steps = json["steps"].array.map(UpdateStep.init)
        startedAt = json["started_at"].str
        finishedAt = json["finished_at"].str
    }

    static let none = UpdateProgress(json: .null)
}

/// One Bordo service and whether it already runs the latest release.
struct ServiceVersion: Equatable, Identifiable {
    var id: String { name }
    let name: String
    /// Docker's state: running, exited, absent, ...
    let state: String
    let upToDate: Bool

    init(json: JSON) {
        name = json["name"].str
        state = json["state"].str
        upToDate = json["up_to_date"].bool ?? false
    }

    /// Names a person would use.
    var friendlyName: String {
        switch name {
        case "bordod": return "Control plane"
        case "bordo-agent": return "Agent"
        case "bordo-sandbox": return "Code sandbox"
        case "bordo-console": return "Web console"
        case "cloudflared": return "Tunnel"
        default: return name
        }
    }

    var isPresent: Bool { state != "absent" }
}

struct UpdateStatus: Equatable {
    /// False when the update helper (the supervisor) is not running on this server.
    let supervisor: Bool
    let error: String?
    let manifestError: String?
    let currentVersion: String
    let latestVersion: String
    let updateAvailable: Bool
    let canRollback: Bool
    /// False when this release needs a newer update helper than the one installed.
    let helperNewEnough: Bool
    let helperMessage: String?
    let services: [ServiceVersion]
    let progress: UpdateProgress

    init(json: JSON) {
        supervisor = json["supervisor"].bool ?? false
        error = json["error"].string.flatMap { $0.isEmpty ? nil : $0 }
        manifestError = json["manifest_error"].string.flatMap { $0.isEmpty ? nil : $0 }
        currentVersion = json["current_version"].str
        latestVersion = json["latest_version"].str
        updateAvailable = json["update_available"].bool ?? false
        canRollback = json["can_rollback"].bool ?? false
        helperNewEnough = json["supervisor_ok"].bool ?? true
        helperMessage = json["supervisor_message"].string.flatMap { $0.isEmpty ? nil : $0 }
        services = json["services"].array.map(ServiceVersion.init).filter(\.isPresent)
        progress = json["update"].isNull ? .none : UpdateProgress(json: json["update"])
    }

    /// The server can be updated from the phone right now.
    var canApply: Bool { supervisor && updateAvailable && helperNewEnough && !progress.phase.isRunning }
}
